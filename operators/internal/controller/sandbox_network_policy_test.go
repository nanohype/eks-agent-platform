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

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestSandboxNetworkPoliciesReportARefusedWrite: a policy write the API server
// refuses fails the reconcile, wrapped with what it was writing. A pool's
// workers, its metrics bridge and a session pod each run under their policy's
// deny-all ingress and narrowed egress, so reconciling past a refused write
// would bring them up with neither.
func TestSandboxNetworkPoliciesReportARefusedWrite(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("admission refused the write")
	s := sandboxPoolScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
				return refused
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	pool, p := sandboxPoolFixture()
	box := &agentsv1alpha1.AgentSandbox{ObjectMeta: metav1.ObjectMeta{Name: "session", Namespace: ctrlTestNS}}
	pr := &SandboxPoolReconciler{Client: cl, Scheme: s}
	br := &AgentSandboxReconciler{Client: cl, Scheme: s}

	for _, tc := range []struct {
		renderer, wrap string
		write          func() error
	}{
		{"ensureSandboxNetworkPolicy", "network policy: ", func() error { return pr.ensureSandboxNetworkPolicy(ctx, pool, p) }},
		{"ensureMetricsBridgeNetworkPolicy", "metrics bridge network policy: ", func() error { return pr.ensureMetricsBridgeNetworkPolicy(ctx, pool, p) }},
		{"ensureAgentSandboxNetworkPolicy", "network policy: ", func() error { return br.ensureAgentSandboxNetworkPolicy(ctx, box, p) }},
	} {
		err := tc.write()
		if !errors.Is(err, refused) || !strings.HasPrefix(err.Error(), tc.wrap) {
			t.Errorf("%s = %v, want the refusal wrapped as %q", tc.renderer, err, tc.wrap+refused.Error())
		}
	}
}
