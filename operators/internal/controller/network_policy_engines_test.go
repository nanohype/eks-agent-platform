/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestAnotherEngineTakesTheStandardPolicies: main hands the reconcilers the network
// engine as it was set, whatever it says. A NetworkPolicy is what every engine enforces,
// so under a name that is not Cilium's the operator writes the standard policies. A
// renderer that wrote them for the kubernetes engine by name would leave a cluster on
// any other with no egress policy and no error.
func TestAnotherEngineTakesTheStandardPolicies(t *testing.T) {
	for _, engine := range []string{"", "calico"} {
		for _, isolation := range []string{"namespace", isolationVCluster} {
			t.Run(engine+"/"+isolation, func(t *testing.T) {
				comparePolicies(t, writtenPolicies(t, restoredPolicies(t, engine, isolation).host), policiesOnRecord(t, kubernetesEngine, isolation))
			})
		}
	}
}

// TestCiliumPoliciesAreSkippedWhereTheirKindIsNotServed: each Cilium renderer
// skips a write whose kind the API server does not serve, and returns no error.
// So under the cilium engine, the default, a cluster without Cilium's CRDs
// reconciles with no egress policy for the namespace, its gateway or its fleets:
// the standard policies stand aside for the engine, and the Cilium ones for the
// missing kind.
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
