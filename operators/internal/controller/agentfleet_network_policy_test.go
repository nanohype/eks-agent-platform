/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"maps"
	"slices"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
)

// TestFleetNetworkPolicyAdmitsNoIngressSource: the fleet policy selects the
// fleet's pods alone and declares Ingress among its types with no rule, which
// admits no source of its own. Dropping the type leaves the fleet's ingress
// unrestricted by it.
func TestFleetNetworkPolicyAdmitsNoIngressSource(t *testing.T) {
	p := newPlatform(ctrlTestPlatform, "team")
	cl := newPolicyClient(t)
	r := &AgentFleetReconciler{Client: cl, NetworkEngine: "kubernetes"}
	fleet := &agentsv1alpha1.AgentFleet{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: PlatformNamespace(p)}}

	if err := r.ensureFleetNetworkPolicy(context.Background(), fleet, p); err != nil {
		t.Fatalf("ensureFleetNetworkPolicy: %v", err)
	}
	np := fetchPolicy(t, cl, p, "fleet-workers")
	if want := map[string]string{LabelFleet: fleet.Name}; !maps.Equal(np.Spec.PodSelector.MatchLabels, want) ||
		len(np.Spec.PodSelector.MatchExpressions) != 0 {
		t.Errorf("fleet-workers selects %+v, want the fleet's pods alone, %v", np.Spec.PodSelector, want)
	}
	if !slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
		t.Errorf("fleet-workers declares no Ingress policy type, so it restricts no ingress: %v", np.Spec.PolicyTypes)
	}
	if len(np.Spec.Ingress) != 0 {
		t.Errorf("fleet-workers admits ingress %+v, want no source", np.Spec.Ingress)
	}
}
