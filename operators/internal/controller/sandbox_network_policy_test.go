/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestSandboxPoliciesHoldTheirPodsToTheirRules: the pool's workers and a
// session pod run agent tool calls, so their policies admit no ingress source,
// and allow egress to kube-dns and to TCP 443 alone, on any address but the
// cloud instance-metadata endpoint. The metrics bridge shares that egress.
// Widened to every port, the rule would hand a tool call any service the cluster
// runs, and without the exception the node's credentials too, which that endpoint
// serves on port 80.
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
	assertKubeDNSRule(t, policy, egress[0])
	// The endpoint's address is written out rather than read from the constant the
	// rule is built from, which would agree with whatever that said.
	https := egress[1]
	if len(https.To) != 1 || https.To[0].IPBlock == nil || https.To[0].IPBlock.CIDR != "0.0.0.0/0" ||
		!slices.Equal(https.To[0].IPBlock.Except, []string{"169.254.169.254/32"}) {
		t.Errorf("%s's HTTPS rule reaches %+v, want every address but the metadata endpoint, 169.254.169.254/32", policy, https.To)
	}
	if got := policyPorts(https.Ports); !slices.Equal(got, []string{"443/TCP"}) {
		t.Errorf("%s's HTTPS rule opens %v, want TCP 443 alone", policy, got)
	}
}

// assertKubeDNSRule holds a policy's DNS rule to the host's resolver, on port 53
// over UDP and TCP.
func assertKubeDNSRule(t *testing.T, policy string, dns networkingv1.NetworkPolicyEgressRule) {
	t.Helper()
	if len(dns.To) != 1 || dns.To[0].NamespaceSelector == nil || dns.To[0].PodSelector == nil ||
		!maps.Equal(dns.To[0].NamespaceSelector.MatchLabels, map[string]string{"kubernetes.io/metadata.name": "kube-system"}) ||
		!maps.Equal(dns.To[0].PodSelector.MatchLabels, map[string]string{"k8s-app": "kube-dns"}) {
		t.Errorf("%s's DNS rule reaches %+v, want kube-dns in kube-system", policy, dns.To)
	}
	if got := policyPorts(dns.Ports); !slices.Equal(got, []string{"53/UDP", "53/TCP"}) {
		t.Errorf("%s's DNS rule opens %v, want 53 over UDP and TCP", policy, got)
	}
}

// policyPorts renders a rule's ports as number/protocol, in order. A port with
// no number reads "every", a range by both its ends, and one with no protocol
// takes TCP, as the API server defaults it.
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
		if port.EndPort != nil {
			number += fmt.Sprintf("-%d", *port.EndPort)
		}
		out = append(out, number+"/"+string(protocol))
	}
	return out
}
