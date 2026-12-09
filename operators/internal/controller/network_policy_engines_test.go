/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestStandardEgressPoliciesStandAsideUnderCilium: under the cilium engine the
// tenant, gateway and fleet egress policies are CiliumNetworkPolicies, which can
// name the Pod Identity endpoint as the host entity it is there. The standard
// policies they replace are not written beside them: policies are additive, so
// a second allow-list would be one more place for the two engines' rules to
// disagree.
func TestStandardEgressPoliciesStandAsideUnderCilium(t *testing.T) {
	ctx := context.Background()
	p := newPlatform(ctrlTestPlatform, "team")
	cl := newPolicyClient(t)
	pr := &PlatformReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}
	fr := &AgentFleetReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}
	fleet := &agentsv1alpha1.AgentFleet{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: PlatformNamespace(p)}}

	for _, tc := range []struct {
		policy string
		write  func() error
	}{
		{"tenant-egress", func() error { return pr.ensureNetworkPolicy(ctx, p) }},
		{"gateway-egress", func() error { return pr.ensureGatewayEgressPolicy(ctx, p) }},
		{"fleet-workers", func() error { return fr.ensureFleetNetworkPolicy(ctx, fleet, p) }},
	} {
		if err := tc.write(); err != nil {
			t.Fatalf("%s under cilium: %v", tc.policy, err)
		}
		err := cl.Get(ctx, types.NamespacedName{Namespace: PlatformNamespace(p), Name: tc.policy}, &networkingv1.NetworkPolicy{})
		if !apierrors.IsNotFound(err) {
			t.Errorf("%s: a standard NetworkPolicy was written under the cilium engine (get: %v)", tc.policy, err)
		}
	}
}

// TestCiliumPoliciesAreSkippedWhereTheirKindIsNotServed: each Cilium renderer
// skips a write whose kind the API server does not serve, and returns no error.
// So under the cilium engine, the default, a cluster without Cilium's CRDs
// reconciles with neither engine's policy in place: the standard policies stand
// aside for the engine, and the Cilium ones for the missing kind.
//
// The client answers as a real one does when discovery finds no such kind. The
// fake client alone stores an unstructured object of any kind, so the writes
// would succeed and the skip would never run.
func TestCiliumPoliciesAreSkippedWhereTheirKindIsNotServed(t *testing.T) {
	ctx := context.Background()
	p := newPlatform(ctrlTestPlatform, "team")
	asked := 0
	cl := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if obj.GetObjectKind().GroupVersionKind() == ciliumNetworkPolicyGVK {
				asked++
				return &apimeta.NoKindMatchError{GroupKind: ciliumNetworkPolicyGVK.GroupKind(), SearchedVersions: []string{ciliumNetworkPolicyGVK.Version}}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			t.Errorf("created %s %s after its kind was not served", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName())
			return nil
		},
	}).Build()
	pr := &PlatformReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}
	fr := &AgentFleetReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}
	fleet := &agentsv1alpha1.AgentFleet{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: PlatformNamespace(p)}}

	for _, tc := range []struct {
		renderer string
		write    func() error
	}{
		{"ensureTenantCiliumEgress", func() error { return pr.ensureTenantCiliumEgress(ctx, p) }},
		{"ensureGatewayCiliumEgress", func() error { return pr.ensureGatewayCiliumEgress(ctx, p) }},
		{"ensureFleetCiliumEgress", func() error { return fr.ensureFleetCiliumEgress(ctx, fleet, p) }},
		{"ensureVClusterControlPlaneEgress", func() error { return pr.ensureVClusterControlPlaneEgress(ctx, p) }},
		{"ensureVClusterAPIAccess", func() error { return pr.ensureVClusterAPIAccess(ctx, p) }},
	} {
		before := asked
		if err := tc.write(); err != nil {
			t.Errorf("%s with no CiliumNetworkPolicy kind served = %v, want the write skipped", tc.renderer, err)
		}
		if asked == before {
			t.Errorf("%s never asked for a CiliumNetworkPolicy; the skip went untested", tc.renderer)
		}
	}
}
