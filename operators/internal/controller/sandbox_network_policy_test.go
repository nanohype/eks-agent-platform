/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestSandboxNetworkPoliciesReportARefusedWrite: a policy write the API server
// refuses fails the reconcile, wrapped with what it was writing, rather than
// passing as written. Each of the three policies is what confines its pods'
// ingress and egress beyond what the namespace's own policies allow.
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

// TestSandboxPoliciesHoldTheirPodsToTheirRules: the pool's workers and a
// session pod run agent tool calls, so their policies admit no ingress source,
// and allow egress to kube-dns and to TCP 443 alone, on any address but the
// cloud instance-metadata endpoint. The metrics bridge shares that egress. A
// rule widened to every port, or an address block that lost its exception,
// would hand a tool call the node's credentials or any service the cluster
// runs.
func TestSandboxPoliciesHoldTheirPodsToTheirRules(t *testing.T) {
	ctx := context.Background()
	s := sandboxPoolScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	pool, p := sandboxPoolFixture()
	box := &agentsv1alpha1.AgentSandbox{ObjectMeta: metav1.ObjectMeta{Name: "session", Namespace: ctrlTestNS}}
	pr := &SandboxPoolReconciler{Client: cl, Scheme: s}
	br := &AgentSandboxReconciler{Client: cl, Scheme: s}

	for _, tc := range []struct {
		policy    string
		noIngress bool
		write     func() error
	}{
		{sandboxResourceName(pool), true, func() error { return pr.ensureSandboxNetworkPolicy(ctx, pool, p) }},
		{agentSandboxResourceName(box), true, func() error { return br.ensureAgentSandboxNetworkPolicy(ctx, box, p) }},
		{metricsBridgeName(pool), false, func() error { return pr.ensureMetricsBridgeNetworkPolicy(ctx, pool, p) }},
	} {
		if err := tc.write(); err != nil {
			t.Fatalf("%s: %v", tc.policy, err)
		}
		np := fetchPolicy(t, cl, p, tc.policy)
		if !slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
			t.Errorf("%s declares no Ingress policy type, so it restricts no ingress: %v", tc.policy, np.Spec.PolicyTypes)
		}
		if tc.noIngress && len(np.Spec.Ingress) != 0 {
			t.Errorf("%s admits ingress %+v, want no source", tc.policy, np.Spec.Ingress)
		}
		assertSandboxEgress(t, tc.policy, np.Spec.Egress)
	}
}

// assertSandboxEgress holds a sandbox policy's egress to its two rules:
// kube-dns on UDP and TCP 53, and TCP 443 on any address but the metadata
// endpoint.
func assertSandboxEgress(t *testing.T, policy string, egress []networkingv1.NetworkPolicyEgressRule) {
	t.Helper()
	if len(egress) != 2 {
		t.Fatalf("%s carries %d egress rules, want kube-dns and HTTPS: %+v", policy, len(egress), egress)
	}
	dns, https := egress[0], egress[1]
	if len(dns.To) != 1 || dns.To[0].NamespaceSelector == nil || dns.To[0].PodSelector == nil ||
		dns.To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kube-system" ||
		dns.To[0].PodSelector.MatchLabels["k8s-app"] != "kube-dns" {
		t.Errorf("%s's first egress rule reaches %+v, want kube-dns in kube-system", policy, dns.To)
	}
	if got := policyPorts(dns.Ports); !slices.Equal(got, []string{"53/UDP", "53/TCP"}) {
		t.Errorf("%s's DNS rule opens %v, want 53 over UDP and TCP", policy, got)
	}
	if len(https.To) != 1 || https.To[0].IPBlock == nil || https.To[0].IPBlock.CIDR != "0.0.0.0/0" ||
		!slices.Equal(https.To[0].IPBlock.Except, []string{metadataServiceCIDR}) {
		t.Errorf("%s's HTTPS rule reaches %+v, want every address but the metadata endpoint, %s", policy, https.To, metadataServiceCIDR)
	}
	if got := policyPorts(https.Ports); !slices.Equal(got, []string{"443/TCP"}) {
		t.Errorf("%s's HTTPS rule opens %v, want TCP 443 alone", policy, got)
	}
}

// policyPorts renders a rule's ports as number/protocol, in order. A port with
// no number reads "every", and one with no protocol takes TCP, as the API
// server defaults it.
func policyPorts(ports []networkingv1.NetworkPolicyPort) []string {
	out := make([]string, 0, len(ports))
	for _, port := range ports {
		protocol := corev1.ProtocolTCP
		if port.Protocol != nil {
			protocol = *port.Protocol
		}
		number := "every"
		if port.Port != nil {
			number = port.Port.String()
		}
		out = append(out, number+"/"+string(protocol))
	}
	return out
}
