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
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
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

// TestFleetEgressAllowsTheTenantsFourDestinations: on the kubernetes engine the
// fleet policy's egress is tenant-egress's without the datastore rule, which
// tenant-egress alone carries. The two are written apart, one per fleet and one
// per namespace, so a destination changed in one and not the other fails here.
func TestFleetEgressAllowsTheTenantsFourDestinations(t *testing.T) {
	ctx := context.Background()
	p := newPlatform(ctrlTestPlatform, "team")
	p.Spec.Datastores = []platformv1alpha1.DatastoreSpec{{Name: "orders", Kind: platformv1alpha1.DatastoreRelational}}
	cl := newPolicyClient(t)
	fleet := &agentsv1alpha1.AgentFleet{ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: PlatformNamespace(p)}}
	if err := (&PlatformReconciler{Client: cl, NetworkEngine: "kubernetes"}).ensureNetworkPolicy(ctx, p); err != nil {
		t.Fatalf("ensureNetworkPolicy: %v", err)
	}
	if err := (&AgentFleetReconciler{Client: cl, NetworkEngine: "kubernetes"}).ensureFleetNetworkPolicy(ctx, fleet, p); err != nil {
		t.Fatalf("ensureFleetNetworkPolicy: %v", err)
	}

	tenant := fetchPolicy(t, cl, p, "tenant-egress").Spec.Egress
	fleetEgress := fetchPolicy(t, cl, p, "fleet-workers").Spec.Egress
	if len(fleetEgress) != 4 || len(tenant) != 5 {
		t.Fatalf("tenant-egress carries %d rules and fleet-workers %d, want 5 and 4: four destinations each, and the datastore's in tenant-egress alone", len(tenant), len(fleetEgress))
	}
	if !equality.Semantic.DeepEqual(tenant[:4], fleetEgress) {
		t.Errorf("the fleet's egress differs from tenant-egress's four destinations:\n fleet  %+v\n tenant %+v", fleetEgress, tenant[:4])
	}
	datastore := tenant[4]
	if got := policyPorts(datastore.Ports); len(datastore.To) != 0 || !slices.Equal(got, []string{"5432/TCP"}) {
		t.Errorf("tenant-egress's fifth rule reaches %+v on %v, want the relational datastore's port on any address", datastore.To, got)
	}
}
