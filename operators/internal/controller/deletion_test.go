/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
)

// TestDeletionRemovesWhatWasCreated: an object is moved to another Platform by deleting it
// and creating it again. Its deletion removes what its controller created for its spec.
// The conformance suite tests the same against an API server, which serves neither KEDA's
// kinds nor Envoy's.
func TestDeletionRemovesWhatWasCreated(t *testing.T) {
	ref := commonv1alpha1.LocalRef{Name: ctrlTestPlatform}
	meta := metav1.ObjectMeta{Name: "squad", Namespace: ctrlTestNS}
	secret := corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "keys"}, Key: "key"}
	for _, tc := range []struct {
		kind string
		obj  client.Object
		// creates is how many objects the controller creates for it.
		creates    int
		reconciler func(client.Client, *runtime.Scheme) reconcile.Reconciler
	}{
		{"AgentFleet", scalingFleet("https://sqs.us-west-2.amazonaws.com/123456789012/squad"), 6,
			func(c client.Client, s *runtime.Scheme) reconcile.Reconciler {
				return &AgentFleetReconciler{Client: c, Scheme: s}
			}},
		{"AgentSandbox", &agentsv1alpha1.AgentSandbox{ObjectMeta: meta, Spec: agentsv1alpha1.AgentSandboxSpec{
			PlatformRef: ref, Image: "ghcr.io/acme/session:v1"}}, 2,
			func(c client.Client, s *runtime.Scheme) reconcile.Reconciler {
				return &AgentSandboxReconciler{Client: c, Scheme: s}
			}},
		{"ModelGateway", twoRouteGateway(), 11,
			func(c client.Client, s *runtime.Scheme) reconcile.Reconciler {
				return &ModelGatewayReconciler{Client: c, Scheme: s, Region: "us-west-2"}
			}},
		{"SandboxPool", &agentsv1alpha1.SandboxPool{ObjectMeta: meta, Spec: agentsv1alpha1.SandboxPoolSpec{
			PlatformRef: ref, EnvironmentID: "env-123", EnvironmentKeySecret: secret, APIKeySecret: &secret}}, 6,
			func(c client.Client, s *runtime.Scheme) reconcile.Reconciler {
				return &SandboxPoolReconciler{Client: c, Scheme: s, ShimImage: "ghcr.io/acme/operator:v1"}
			}},
	} {
		for _, phase := range []string{"", phasePending, phaseProvisioning, phaseReady, phaseSuspended, phaseFailed} {
			t.Run(fmt.Sprintf("%s on a Platform %q", tc.kind, phase), func(t *testing.T) {
				ctx, s, p := context.Background(), fleetScheme(t), readyPlatformIn()
				obj := tc.obj.DeepCopyObject().(client.Object)
				// The ServiceAccount is the Platform's.
				seeds := []client.Object{p, obj, &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: tenantSAName, Namespace: PlatformNamespace(p)},
				}}
				if tc.kind != "ModelGateway" {
					seeds = append(seeds, publishedGateway(p, "chat"))
				}
				var created []client.Object
				var names []string
				cl := fake.NewClientBuilder().WithScheme(s).WithObjects(seeds...).WithStatusSubresource(p, obj).
					WithInterceptorFuncs(interceptor.Funcs{
						Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
							gvk, err := c.GroupVersionKindFor(o)
							if err != nil {
								return err
							}
							created = append(created, o.DeepCopyObject().(client.Object))
							names = append(names, gvk.Kind+" "+o.GetName())
							return c.Create(ctx, o, opts...)
						},
					}).Build()
				run := func() {
					t.Helper()
					// The first pass adds the finalizer.
					for range 3 {
						if _, err := tc.reconciler(cl, s).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
							t.Fatalf("reconcile: %v", err)
						}
					}
				}
				run()
				if len(created) != tc.creates {
					t.Fatalf("its controller created %d objects, want %d: %q", len(created), tc.creates, names)
				}

				p.Status.Phase = phase
				if err := cl.Status().Update(ctx, p); err != nil {
					t.Fatal(err)
				}
				if err := cl.Delete(ctx, obj); err != nil {
					t.Fatal(err)
				}
				run()
				if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
					t.Errorf("reading it once deleted: got %v, want it gone", err)
				}
				for i, o := range created {
					if err := cl.Get(ctx, client.ObjectKeyFromObject(o), o); !apierrors.IsNotFound(err) {
						t.Errorf("reading %s once it was deleted: got %v, want it gone", names[i], err)
					}
				}
			})
		}
	}
}
