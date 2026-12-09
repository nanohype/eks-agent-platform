/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// createValidation and updateValidation are the field validation a write asks
// the API server for.
func createValidation(opts []client.CreateOption) string {
	return (&client.CreateOptions{}).ApplyOptions(opts).FieldValidation
}

func updateValidation(opts []client.UpdateOption) string {
	return (&client.UpdateOptions{}).ApplyOptions(opts).FieldValidation
}

// TestEveryGatewayWriteIsStrict: the API server holds a write to its CRD only
// when the write asks it to. The render creates one resource of every kind and
// updates them on a later pass, and each of those writes has to ask.
func TestEveryGatewayWriteIsStrict(t *testing.T) {
	s := mgwScheme(t)
	ctx := context.Background()
	created := map[string]bool{}
	var updated, loose []string
	record := func(verb string, obj client.Object, validation string) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return
		}
		if verb == "create" {
			created[u.GetKind()] = true
		} else {
			updated = append(updated, u.GetKind())
		}
		if validation != metav1.FieldValidationStrict {
			loose = append(loose, verb+" "+u.GetKind()+" "+u.GetName()+" asked for "+strings.TrimSpace(validation+" (the server default)"))
		}
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				record("create", obj, createValidation(opts))
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				record("update", obj, updateValidation(opts))
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: "baseline-gr", GuardrailVersion: "3"}

	if _, err := r.reconcileSelf(ctx, twoRouteGateway()); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	// Another region rewrites the Backend, its TLS policy and the security
	// policies; another model, the route.
	r.Region = "eu-west-1"
	mg := twoRouteGateway()
	mg.Spec.Routes[0].ModelID = "anthropic.claude-opus-4-6-v1:0"
	if _, err := r.reconcileSelf(ctx, mg); err != nil {
		t.Fatalf("second pass: %v", err)
	}

	if got := strings.Join(slices.Sorted(maps.Keys(created)), " "); got != "AIGatewayRoute AIServiceBackend Backend BackendSecurityPolicy BackendTLSPolicy BackendTrafficPolicy ClientTrafficPolicy EnvoyProxy Gateway" {
		t.Errorf("created %s; want one resource of every kind the gateway renders", got)
	}
	for _, kind := range []string{"AIGatewayRoute", "Backend"} {
		if !slices.Contains(updated, kind) {
			t.Errorf("the second pass updated %v; want the %s among them", updated, kind)
		}
	}
	for _, w := range loose {
		t.Error(w)
	}
}

// routeKind reports whether obj is the rendered AIGatewayRoute.
func routeKind(obj client.Object) bool {
	u, ok := obj.(*unstructured.Unstructured)
	return ok && u.GetKind() == "AIGatewayRoute"
}

// refusingRoutes builds an interceptor that answers the AIGatewayRoute's
// create with err.
func refusingRoutes(err error) interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if routeKind(obj) {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
	}
}

// TestARefusedWriteFailsThePass: a write the API server refuses as rendered
// cannot succeed on a retry, so the pass reports Failed and carries the
// refusal for the status, and still returns it to be retried and counted. Any
// other failed write comes back with no phase, for a retry to settle.
func TestARefusedWriteFailsThePass(t *testing.T) {
	gk := schema.GroupKind{Group: aiGatewayGV.Group, Kind: "AIGatewayRoute"}
	route := ctrlTestPlatform + "-gateway"
	cases := []struct {
		name      string
		err       error
		wantPhase string
	}{
		{
			name:      "a field the CRD does not define, refused by strict validation",
			err:       apierrors.NewBadRequest(`strict decoding error: unknown field "spec.rules[0].backendRefs[0].bodyMutation"`),
			wantPhase: phaseFailed,
		},
		{
			name: "a value the CRD's schema does not admit",
			err: apierrors.NewInvalid(gk, route, field.ErrorList{
				field.NotSupported(field.NewPath("spec", "rules").Index(0).Child("matches").Index(0).Child("headers").Index(0).Child("type"), "Exact", []string{"RegularExpression"}),
			}),
			wantPhase: phaseFailed,
		},
		{
			name:      "an API server that did not answer",
			err:       apierrors.NewServiceUnavailable("etcd leader changed"),
			wantPhase: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := mgwScheme(t)
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).
				WithInterceptorFuncs(refusingRoutes(tc.err)).Build()
			r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}

			res, err := r.reconcileSelf(context.Background(), twoRouteGateway())
			if !errors.Is(err, tc.err) {
				t.Fatalf("got %v, want the write's error returned", err)
			}
			if res.phase != tc.wantPhase {
				t.Fatalf("phase %q, want %q", res.phase, tc.wantPhase)
			}
			if tc.wantPhase == "" {
				if res.refused != "" {
					t.Errorf("a pass with no phase carried a refusal: %q", res.refused)
				}
				return
			}
			if want := "ensure AIGatewayRoute " + route + ": " + tc.err.Error(); res.refused != want {
				t.Errorf("refused %q, want %q", res.refused, want)
			}
			if res.endpoint != "" || len(res.routes) != 0 {
				t.Errorf("a Failed pass published endpoint %q and routes %v", res.endpoint, res.routes)
			}
		})
	}
}

// A refusal longer than a condition holds is written cut to fit, at the length
// every CRD holds a condition's message to (TestConditionMessageMaxIsEveryCRDsLimit),
// with the cut marked. The API server's text is its own, and a CRD with many
// fields can be refused at length.
func TestARefusalLongerThanAConditionHoldsIsWrittenCut(t *testing.T) {
	s := mgwScheme(t)
	mg := twoRouteGateway()
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(mg).WithStatusSubresource(mg).Build()
	r := &ModelGatewayReconciler{Client: cl, Scheme: s}

	refused := "ensure AIGatewayRoute p-gateway: " + strings.Repeat("unknown field; ", conditionMessageMax/8)
	if err := r.modelGatewayApplyStatus(context.Background(), mg, gatewayReconcileResult{phase: phaseFailed, refused: refused}); err != nil {
		t.Fatalf("applyStatus: %v", err)
	}
	var got agentsv1alpha1.ModelGateway
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(mg), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	for _, c := range got.Status.Conditions {
		if c.Type != "RoutesReconciled" {
			continue
		}
		if c.Reason != reasonResourceRefused || len([]rune(c.Message)) > conditionMessageMax || !strings.HasSuffix(c.Message, conditionMessageCut) {
			t.Errorf("RoutesReconciled is %s with a %d-character message, want %s cut to at most %d", c.Reason, len([]rune(c.Message)), reasonResourceRefused, conditionMessageMax)
		}
		return
	}
	t.Fatal("no RoutesReconciled condition was written")
}

// TestARefusedWriteWithdrawsWhatAReadyGatewayClaimed is the case strict
// validation exists for. A Ready gateway, every route guarded, meets an AI
// Gateway whose AIGatewayRoute has no bodyMutation. The fake API server here
// answers the way the real one does: a strict write carrying the field is
// refused, and any other write has the field dropped and stored without it.
// The pass that follows has to leave the gateway Failed, the refusal named and
// nothing claimed, rather than Ready with every route guarded.
func TestARefusedWriteWithdrawsWhatAReadyGatewayClaimed(t *testing.T) {
	s := mgwScheme(t)
	ctx := context.Background()
	mg := twoRouteGateway()
	mg.Finalizers = []string{modelGatewayFinalizer}
	withoutBodyMutation := false
	write := func(obj client.Object, validation string) error {
		if !withoutBodyMutation || !routeKind(obj) {
			return nil
		}
		// The rules are edited in place: NestedSlice would hand back copies.
		rules, _ := obj.(*unstructured.Unstructured).Object["spec"].(map[string]any)["rules"].([]any)
		for i, r := range rules {
			refs, _ := r.(map[string]any)["backendRefs"].([]any)
			for j, ref := range refs {
				if _, ok := ref.(map[string]any)["bodyMutation"]; !ok {
					continue
				}
				if validation == metav1.FieldValidationStrict {
					return apierrors.NewBadRequest(fmt.Sprintf(`strict decoding error: unknown field "spec.rules[%d].backendRefs[%d].bodyMutation"`, i, j))
				}
				delete(ref.(map[string]any), "bodyMutation")
			}
		}
		return nil
	}
	cl := fake.NewClientBuilder().WithScheme(s).
		WithObjects(readyTestPlatform(), mg).WithStatusSubresource(mg).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := write(obj, createValidation(opts)); err != nil {
					return err
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if err := write(obj, updateValidation(opts)); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: "baseline-gr", GuardrailVersion: "3"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: mg.Namespace, Name: mg.Name}}
	stored := func() agentsv1alpha1.ModelGateway {
		t.Helper()
		var got agentsv1alpha1.ModelGateway
		if err := cl.Get(ctx, req.NamespacedName, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile (render): %v", err)
	}
	setGatewayProgrammed(t, cl, "True", "Programmed")
	seedServingEnvoyPod(t, cl)
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("Reconcile (programmed): %v", err)
	}
	before := stored()
	if gc := findCondition(before.Status.Conditions, guardrailConditionType); before.Status.Phase != phaseReady || gc == nil || gc.Status != metav1.ConditionFalse {
		t.Fatalf("before the CRD changes: phase %q, %s %+v; want Ready with every route guarded", before.Status.Phase, guardrailConditionType, gc)
	}

	// The data plane moves to an AI Gateway without the field. The stored
	// route has lost it, so the next pass rewrites the route.
	withoutBodyMutation = true
	route := getRendered(t, cl, aiGatewayGV, "AIGatewayRoute", ctrlTestPlatform+"-gateway")
	if err := cl.Update(ctx, route); err != nil {
		t.Fatalf("drop bodyMutation from the stored route: %v", err)
	}
	_, err := r.Reconcile(ctx, req)
	if !apierrors.IsBadRequest(err) {
		t.Fatalf("got %v, want the route's write refused", err)
	}

	after := stored()
	if after.Status.Phase != phaseFailed || after.Status.Endpoint != "" || len(after.Status.Routes) != 0 {
		t.Errorf("phase %q, endpoint %q, routes %v; want Failed with nothing published",
			after.Status.Phase, after.Status.Endpoint, after.Status.Routes)
	}
	for typ, status := range map[string]metav1.ConditionStatus{
		"RoutesReconciled":     metav1.ConditionFalse,
		dataPlaneConditionType: metav1.ConditionUnknown,
		guardrailConditionType: metav1.ConditionUnknown,
	} {
		c := findCondition(after.Status.Conditions, typ)
		if c == nil || c.Status != status || c.Reason != reasonResourceRefused {
			t.Errorf("%s: got %+v, want %s/%s", typ, c, status, reasonResourceRefused)
		}
	}
	if c := findCondition(after.Status.Conditions, "RoutesReconciled"); c == nil || !strings.Contains(c.Message, `backendRefs[0].bodyMutation`) {
		t.Errorf("RoutesReconciled does not name the refused field: %+v", c)
	}
}
