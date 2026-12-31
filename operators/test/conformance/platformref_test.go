/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// platformRefIsImmutable: obj belongs to the Platform "first" for its lifetime. The API
// server refuses another platformRef, an object without one and an object without a spec.
// To the first it answers that the noun, such as "fleet", has to be deleted and created
// again. Every other field stays open to change: rest is a merge patch that changes each
// of them, and obj sets those that have no default, so that each has a value to change.
//
// There is no Platform "first", as when its name is mistyped. Deleting obj takes it away
// all the same, so that it can be created again under the right name. reconcile runs its
// controller.
func platformRefIsImmutable[T client.Object](t *testing.T, noun string, obj T, rest string, reconcile func(context.Context, *testing.T, T)) {
	t.Helper()
	ctx := context.Background()
	ensureNs(ctx, t)
	mustCreate(ctx, t, obj)

	immutable := "platformRef is immutable; to change it, delete the " + noun + " and create it again"
	for _, tc := range []struct {
		change, patch, refusal string
		patchType              types.PatchType
	}{
		{"another Platform", `{"spec":{"platformRef":{"name":"second"}}}`, immutable, types.MergePatchType},
		{"a longer name", `{"spec":{"platformRef":{"name":"first-2"}}}`, immutable, types.MergePatchType},
		{"an empty name", `{"spec":{"platformRef":{"name":""}}}`, immutable, types.MergePatchType},
		{"no Platform", `{"spec":{"platformRef":null}}`, "spec.platformRef: Required value", types.MergePatchType},
		{"no spec", `{"spec":null}`, "spec: Required value", types.MergePatchType},
		{"a null Platform", `[{"op":"replace","path":"/spec/platformRef","value":null}]`, "spec.platformRef: ", types.JSONPatchType},
		{"a null spec", `[{"op":"replace","path":"/spec","value":null}]`, "spec: ", types.JSONPatchType},
		{"every other field", rest, "", types.MergePatchType},
	} {
		err := k8sClient.Patch(ctx, obj.DeepCopyObject().(client.Object), client.RawPatch(tc.patchType, []byte(tc.patch)),
			client.FieldValidation(metav1.FieldValidationStrict))
		switch {
		case tc.refusal == "" && err != nil:
			t.Errorf("%s: %v, want it accepted", tc.change, err)
		case tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)):
			t.Errorf("%s: got %v, want it refused with %q", tc.change, err, tc.refusal)
		}
	}

	reconcile(ctx, t, obj)
	deleteOne(ctx, t, obj, reconcile)
}

// deleteOne deletes obj and wants it gone once its controller has run.
func deleteOne[T client.Object](ctx context.Context, t *testing.T, obj T, reconcile func(context.Context, *testing.T, T)) {
	t.Helper()
	if err := k8sClient.Delete(ctx, obj); err != nil {
		t.Fatalf("delete it: %v", err)
	}
	reconcile(ctx, t, obj)
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object)); !apierrors.IsNotFound(err) {
		t.Errorf("reading it once deleted: got %v, want it gone", err)
	}
}

// deletionRemovesTheWorkload deletes an object that runs on a Ready Platform, once for
// each phase the operator gives a Platform, and wants its Deployments, Pods, Services and
// NetworkPolicies gone with it, so that it can be created again for another Platform.
// create makes the object, reconcile runs its controller, and running is how many of
// those it has until it is deleted.
func deletionRemovesTheWorkload[T client.Object](t *testing.T, running int,
	create func(context.Context, *testing.T, *platformv1alpha1.Platform) T, reconcile func(context.Context, *testing.T, T),
) {
	for _, phase := range []string{phaseProvisioning, phaseReady, phaseSuspended, phaseFailed} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)
			p := readySandboxPlatform(ctx, t)
			obj := create(ctx, t, p)
			reconcile(ctx, t, obj)

			// inNamespace names what of those stands in the Platform's namespace.
			inNamespace := func() []string {
				t.Helper()
				var found []string
				for _, list := range []client.ObjectList{
					&appsv1.DeploymentList{}, &corev1.PodList{}, &corev1.ServiceList{}, &networkingv1.NetworkPolicyList{},
				} {
					if err := k8sClient.List(ctx, list, client.InNamespace(p.Status.Namespace)); err != nil {
						t.Fatalf("list %T: %v", list, err)
					}
					if err := apimeta.EachListItem(list, func(item runtime.Object) error {
						found = append(found, fmt.Sprintf("%T %s", item, item.(client.Object).GetName()))
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				return found
			}
			if got := inNamespace(); len(got) != running {
				t.Fatalf("while it runs, it has %q, want %d of them", got, running)
			}

			p.Status.Phase = phase
			if err := k8sClient.Status().Update(ctx, p); err != nil {
				t.Fatalf("set the Platform %s: %v", phase, err)
			}
			deleteOne(ctx, t, obj, reconcile)
			if got := inNamespace(); len(got) != 0 {
				t.Errorf("once it was deleted, the namespace still held %q", got)
			}
		})
	}
}
