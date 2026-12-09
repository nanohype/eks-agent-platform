/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// errAPIServer stands for any failed API call that is neither NotFound, a
// missing kind, nor the API server refusing the object as rendered, which
// modelgateway_strict_test.go covers: a failure the reconciler has to return
// for a retry, never read as a state of the gateway.
var errAPIServer = errors.New("apiserver unavailable")

// isKind reports whether obj is a generated resource of the given kind.
func isKind(obj client.Object, kind string) bool {
	u, ok := obj.(*unstructured.Unstructured)
	return ok && u.GetKind() == kind
}

// renderedRouteExists reports whether the AIGatewayRoute, which carries every
// route's guardrail, was written.
func renderedRouteExists(t *testing.T, cl client.Client) bool {
	t.Helper()
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(aiGatewayGV.WithKind("AIGatewayRoute"))
	key := types.NamespacedName{Namespace: "tenants-" + ctrlTestPlatform, Name: ctrlTestPlatform + "-gateway"}
	return cl.Get(context.Background(), key, route) == nil
}

// TestModelGatewayRenderStopsAtAFailedWrite: every write the render makes can
// fail, and each failure comes back as an error naming the object, never as a
// rendered gateway. The AIGatewayRoute is written after the backends and
// security policies it names, so a write that fails before it leaves no route
// in front of a backend that was never written.
func TestModelGatewayRenderStopsAtAFailedWrite(t *testing.T) {
	s := mgwScheme(t)
	ctx := context.Background()
	gateway, backend, route := ctrlTestPlatform+"-gateway", ctrlTestPlatform+"-bedrock", ctrlTestPlatform+"-chat"
	for _, tc := range []struct {
		kind string
		// object is how the error names the write: verb, kind and name.
		object string
		// deleted: the write is the delete of the rate-limit policy, which the
		// render makes when no route sets a limit.
		deleted bool
		// routeWritten: the AIGatewayRoute goes on before this write.
		routeWritten bool
	}{
		{kind: "EnvoyProxy", object: "ensure EnvoyProxy " + gateway},
		{kind: "Gateway", object: "ensure Gateway " + gateway},
		{kind: "ClientTrafficPolicy", object: "ensure ClientTrafficPolicy " + gateway + "-buffer"},
		{kind: "Backend", object: "ensure Backend " + backend},
		{kind: "BackendTLSPolicy", object: "ensure BackendTLSPolicy " + backend + "-tls"},
		{kind: "AIServiceBackend", object: "ensure AIServiceBackend " + route},
		{kind: "BackendSecurityPolicy", object: "ensure BackendSecurityPolicy " + route},
		{kind: "AIGatewayRoute", object: "ensure AIGatewayRoute " + gateway},
		{kind: "BackendTrafficPolicy", object: "ensure BackendTrafficPolicy " + gateway + "-ratelimit", routeWritten: true},
		{kind: "BackendTrafficPolicy", object: "delete BackendTrafficPolicy " + gateway + "-ratelimit", deleted: true, routeWritten: true},
	} {
		name := tc.kind
		if tc.deleted {
			name += " delete"
		}
		t.Run(name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if !tc.deleted && isKind(obj, tc.kind) {
							return errAPIServer
						}
						return c.Create(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if tc.deleted && isKind(obj, tc.kind) {
							return errAPIServer
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
			mg := twoRouteGateway()
			if tc.deleted {
				for i := range mg.Spec.Routes {
					mg.Spec.Routes[i].RateLimit = 0
				}
			}
			res, err := r.reconcileSelf(ctx, mg)
			if !errors.Is(err, errAPIServer) || !strings.Contains(err.Error(), tc.object+":") {
				t.Fatalf("got %v, want the failed write named as %q", err, tc.object)
			}
			if res.phase != "" || res.endpoint != "" || len(res.routes) != 0 {
				t.Errorf("a failed render reported phase %q, endpoint %q and routes %v", res.phase, res.endpoint, res.routes)
			}
			if got := renderedRouteExists(t, cl); got != tc.routeWritten {
				t.Errorf("AIGatewayRoute written = %v after the %s write failed, want %v", got, tc.kind, tc.routeWritten)
			}
		})
	}
}

// TestModelGatewayFailedReadsAreErrors: a read the API server refuses says
// nothing about the Platform or the data plane, so reconcileSelf returns it to
// be retried rather than reading it as Pending or as a state to publish.
func TestModelGatewayFailedReadsAreErrors(t *testing.T) {
	s := mgwScheme(t)
	ctx := context.Background()

	t.Run("the Platform", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*platformv1alpha1.Platform); ok {
						return errAPIServer
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
		res, err := r.reconcileSelf(ctx, twoRouteGateway())
		if !errors.Is(err, errAPIServer) || errors.Is(err, errPlatformNotFound) || !strings.Contains(err.Error(), "get platform") {
			t.Fatalf("got %v, want the failed Platform read, not a missing Platform", err)
		}
		if res.phase != "" {
			t.Errorf("a failed Platform read reported phase %q", res.phase)
		}
		if renderedRouteExists(t, cl) {
			t.Error("the gateway rendered without reading its Platform")
		}
	})

	t.Run("the Gateway status", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					err := c.Get(ctx, key, obj, opts...)
					// Only the read after the apply: the apply's own lookup
					// finds nothing and creates the Gateway.
					if err == nil && isKind(obj, "Gateway") {
						return errAPIServer
					}
					return err
				},
			}).Build()
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
		res, err := r.reconcileSelf(ctx, twoRouteGateway())
		if !errors.Is(err, errAPIServer) || errors.Is(err, errGatewayCRDsNotInstalled) || !strings.Contains(err.Error(), "read Gateway") {
			t.Fatalf("got %v, want the failed Gateway status read, not missing CRDs", err)
		}
		if res.phase != "" || res.endpoint != "" || len(res.routes) != 0 {
			t.Errorf("a failed status read reported phase %q, endpoint %q and routes %v", res.phase, res.endpoint, res.routes)
		}
	})
}

// TestModelGatewayDataPlaneReadsOnlyProgrammed: Envoy Gateway writes Accepted
// beside Programmed, and only Programmed says whether the data plane serves. An
// entry that is not a condition at all is passed over the same way.
func TestModelGatewayDataPlaneReadsOnlyProgrammed(t *testing.T) {
	s := mgwScheme(t)
	ctx := context.Background()
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
	if _, err := r.reconcileSelf(ctx, twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	gw := getRendered(t, cl, gatewayAPIGV, "Gateway", ctrlTestPlatform+"-gateway")
	conds := []any{
		"not a condition",
		map[string]any{
			"type": "Accepted", "status": "True", "reason": "Accepted",
			"message": "accepted by the controller", "observedGeneration": gw.GetGeneration(),
		},
		map[string]any{
			"type": "Programmed", "status": "False", "reason": "NoResources",
			"message": "no ready replica", "observedGeneration": gw.GetGeneration(),
		},
	}
	if err := unstructured.SetNestedSlice(gw.Object, conds, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(ctx, gw); err != nil {
		t.Fatalf("write Gateway status: %v", err)
	}
	dp, err := r.dataPlaneProgrammed(ctx, namesFor(readyTestPlatform()))
	if err != nil {
		t.Fatalf("dataPlaneProgrammed: %v", err)
	}
	if dp.status != metav1.ConditionFalse || dp.reason != reasonGatewayNotProgrammed || !strings.Contains(dp.message, "NoResources") {
		t.Errorf("got %+v, want False/%s relaying Programmed's NoResources rather than Accepted", dp, reasonGatewayNotProgrammed)
	}
}

// TestCleanupGatewayResourcesStopsAtAFailedDelete: a delete or read the API
// server refuses is returned, so the finalizer stays and the next pass tries
// again. The Gateway, deleted after everything that routes through it, is still
// there.
func TestCleanupGatewayResourcesStopsAtAFailedDelete(t *testing.T) {
	s := mgwScheme(t)
	ctx := context.Background()
	cases := []struct {
		name string
		// fails reports whether the interceptor refuses this call.
		fails func(obj client.Object) bool
		want  string
	}{
		{"a route's BackendSecurityPolicy", func(o client.Object) bool { return isKind(o, "BackendSecurityPolicy") }, "delete BackendSecurityPolicy"},
		{"a route's AIServiceBackend", func(o client.Object) bool { return isKind(o, "AIServiceBackend") }, "delete AIServiceBackend"},
		{"the AIGatewayRoute", func(o client.Object) bool { return isKind(o, "AIGatewayRoute") }, "delete AIGatewayRoute"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refuse := false
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if refuse && tc.fails(obj) {
							return errAPIServer
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
			mg := twoRouteGateway()
			if _, err := r.reconcileSelf(ctx, mg); err != nil {
				t.Fatalf("reconcileSelf: %v", err)
			}
			refuse = true
			err := r.cleanupGatewayResources(ctx, mg)
			if !errors.Is(err, errAPIServer) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want the refused %q", err, tc.want)
			}
			getRendered(t, cl, gatewayAPIGV, "Gateway", ctrlTestPlatform+"-gateway")
		})
	}

	t.Run("the Platform read", func(t *testing.T) {
		refuse := false
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*platformv1alpha1.Platform); ok && refuse {
						return errAPIServer
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
		mg := twoRouteGateway()
		if _, err := r.reconcileSelf(ctx, mg); err != nil {
			t.Fatalf("reconcileSelf: %v", err)
		}
		refuse = true
		err := r.cleanupGatewayResources(ctx, mg)
		if !errors.Is(err, errAPIServer) || errors.Is(err, errPlatformNotFound) {
			t.Fatalf("got %v, want the failed Platform read, not a Platform already gone", err)
		}
		if !renderedRouteExists(t, cl) {
			t.Error("cleanup deleted the AIGatewayRoute without reading its Platform")
		}
	})
}

// TestPublishedRoutesFailedList: a ModelGateway list the API server refuses is
// an error to retry, not a gateway that does not exist.
func TestPublishedRoutesFailedList(t *testing.T) {
	s := mgwScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errAPIServer
		},
	}).Build()
	if _, err := publishedRoutes(context.Background(), cl, readyTestPlatform()); !errors.Is(err, errAPIServer) || errors.Is(err, errGatewayNotFound) {
		t.Fatalf("got %v, want the failed list, not errGatewayNotFound", err)
	}
}
