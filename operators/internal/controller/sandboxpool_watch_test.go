/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestPlatformToPools: a Platform event reaches every pool in its namespace that
// references it, and no other.
func TestPlatformToPools(t *testing.T) {
	ctx := context.Background()
	mk := func(name, namespace, platform string) *agentsv1alpha1.SandboxPool {
		p := &agentsv1alpha1.SandboxPool{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		p.Spec.PlatformRef.Name = platform
		return p
	}
	r := &SandboxPoolReconciler{Client: fake.NewClientBuilder().WithScheme(sandboxPoolScheme(t)).WithObjects(
		mk("batch", ctrlTestNS, ctrlTestPlatform),
		mk("interactive", ctrlTestNS, ctrlTestPlatform),
		mk("another-platforms", ctrlTestNS, "another"),
		mk("elsewhere", "other-namespace", ctrlTestPlatform),
	).Build()}
	p := newPlatform(ctrlTestPlatform, "team")
	p.Namespace = ctrlTestNS

	want := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: ctrlTestNS, Name: "batch"}},
		{NamespacedName: types.NamespacedName{Namespace: ctrlTestNS, Name: "interactive"}},
	}
	if got := r.platformToPools(ctx, p); !reflect.DeepEqual(got, want) {
		t.Errorf("platformToPools = %v, want %v", got, want)
	}
	if got := r.platformToPools(ctx, mk("not-a-platform", ctrlTestNS, ctrlTestPlatform)); got != nil {
		t.Errorf("a non-Platform object mapped to %v", got)
	}

	failing := &SandboxPoolReconciler{Client: fake.NewClientBuilder().WithScheme(sandboxPoolScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("boom")
		},
	}).Build()}
	if got := failing.platformToPools(ctx, p); got != nil {
		t.Errorf("a failed list mapped to %v", got)
	}
}
