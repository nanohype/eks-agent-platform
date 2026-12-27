/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"slices"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestStandardPoliciesNameThePodIdentityAgentAlone: on the kubernetes engine the
// tenant's policy and each fleet's name one address, EKS Pod Identity's
// credential endpoint, on TCP 80 alone. The instance-metadata endpoint answers on
// the same port with the node's own credentials, so a second address in the rule
// or a wider block would hand those to every pod the policy selects.
func TestStandardPoliciesNameThePodIdentityAgentAlone(t *testing.T) {
	ctx := context.Background()
	p := newPlatform(ctrlTestPlatform, "team")
	cl := newPolicyClient(t)
	fleet := &agentsv1alpha1.AgentFleet{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: PlatformNamespace(p)}}
	if err := (&PlatformReconciler{Client: cl, NetworkEngine: "kubernetes"}).ensureNetworkPolicy(ctx, p); err != nil {
		t.Fatalf("ensureNetworkPolicy: %v", err)
	}
	if err := (&AgentFleetReconciler{Client: cl, NetworkEngine: "kubernetes"}).ensureFleetNetworkPolicy(ctx, fleet, p); err != nil {
		t.Fatalf("ensureFleetNetworkPolicy: %v", err)
	}
	for _, name := range []string{"tenant-egress", "fleet-workers"} {
		named := 0
		for _, rule := range fetchPolicy(t, cl, p, name).Spec.Egress {
			for _, peer := range rule.To {
				if peer.IPBlock == nil {
					continue
				}
				named++
				if ports := policyPorts(rule.Ports); peer.IPBlock.CIDR != "169.254.170.23/32" || !slices.Equal(ports, []string{"80/TCP"}) {
					t.Errorf("%s opens %v on %s, want TCP 80 on 169.254.170.23/32 alone", name, ports, peer.IPBlock.CIDR)
				}
			}
		}
		if named != 1 {
			t.Errorf("%s names %d addresses, want the credential endpoint's alone", name, named)
		}
	}
}

// TestGatewayEgressPolicyOpensTLSAloneToAnyAddress: the gateway's one egress
// rule with no peer is the one that reaches Bedrock, on any address, so its
// port is its only bound: TCP 443 alone. On every port it would reach any
// service the cluster or the internet runs.
func TestGatewayEgressPolicyOpensTLSAloneToAnyAddress(t *testing.T) {
	p := newPlatform(ctrlTestPlatform, "team")
	cl := newPolicyClient(t)
	r := &PlatformReconciler{Client: cl, NetworkEngine: "kubernetes"}

	if err := r.ensureGatewayEgressPolicy(context.Background(), p); err != nil {
		t.Fatalf("ensureGatewayEgressPolicy: %v", err)
	}
	np := fetchPolicy(t, cl, p, "gateway-egress")
	var open []networkingv1.NetworkPolicyEgressRule
	for _, rule := range np.Spec.Egress {
		if len(rule.To) == 0 {
			open = append(open, rule)
		}
	}
	if len(open) != 1 {
		t.Fatalf("gateway-egress carries %d rules with no peer, want the one to Bedrock: %+v", len(open), np.Spec.Egress)
	}
	if got := policyPorts(open[0].Ports); !slices.Equal(got, []string{"443/TCP"}) {
		t.Errorf("gateway-egress opens %v to any address, want TCP 443 alone", got)
	}
}
