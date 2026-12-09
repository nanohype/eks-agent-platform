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
)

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
