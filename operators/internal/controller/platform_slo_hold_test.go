/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"
	"path"
	"reflect"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// The AppProject is single-writer: ensureAppProject replaces the whole spec on
// every tick, so the rollout hold has to be part of what it renders rather than
// something another controller writes alongside it. These tests pin that the
// rendering follows SLOPolicy hold state in both directions — the property the
// SLO reconciler's effect verification depends on.

func sloPolicyWithHold(name, platform string, engaged bool) *governancev1alpha1.SLOPolicy {
	sp := &governancev1alpha1.SLOPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenants-acme"},
		Spec: governancev1alpha1.SLOPolicySpec{
			PlatformRef:      commonv1alpha1.LocalRef{Name: platform},
			SLI:              governancev1alpha1.SLI{Type: sliTypeAvailability, Metric: "acme_api"},
			Objective:        "0.999",
			OnPageTierBreach: onBreachHoldRollout,
		},
	}
	if engaged {
		ts := metav1.NewTime(time.Now())
		sp.Status.HoldEngagedAt = &ts
	}
	return sp
}

func newHoldPlatform() *platformv1alpha1.Platform {
	return &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: ctrlTestPlatform, Namespace: "tenants-acme"},
		Spec:       platformv1alpha1.PlatformSpec{Tenant: ctrlTestPlatform},
	}
}

func newHoldReconciler(t *testing.T, objs ...client.Object) *PlatformReconciler {
	t.Helper()
	s := sloTestScheme(t)
	cl := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&governancev1alpha1.SLOPolicy{}).
		Build()
	return &PlatformReconciler{Client: cl, Scheme: s}
}

func TestSLOHoldWindows(t *testing.T) {
	p := newHoldPlatform()

	cases := []struct {
		name    string
		policy  *governancev1alpha1.SLOPolicy
		wantLen int
	}{
		{"no hold engaged", sloPolicyWithHold("acme-slo", ctrlTestPlatform, false), 0},
		{"hold engaged", sloPolicyWithHold("acme-slo", ctrlTestPlatform, true), 1},
		// A policy in the same namespace pointing at a different Platform must
		// not hold this one — tenants share a namespace only by accident, but a
		// cross-tenant hold would be a silent outage.
		{"engaged hold for another platform", sloPolicyWithHold("other-slo", "other", true), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newHoldReconciler(t, p, c.policy)
			got, err := r.sloHoldWindows(context.Background(), p)
			if err != nil {
				t.Fatalf("sloHoldWindows: %v", err)
			}
			if len(got) != c.wantLen {
				t.Fatalf("rendered %d windows, want %d", len(got), c.wantLen)
			}
			if c.wantLen > 0 && !isSLOHoldWindow(got[0].(map[string]interface{})) {
				t.Errorf("rendered window is not the one the SLO reconciler looks for: %v", got[0])
			}
		})
	}
}

// One deny window already denies everything in the project, so a second engaged
// policy must not stack duplicates into the spec on every reconcile.
func TestSLOHoldWindowsDoesNotStackDuplicates(t *testing.T) {
	p := newHoldPlatform()
	r := newHoldReconciler(t, p,
		sloPolicyWithHold("acme-slo", ctrlTestPlatform, true),
		sloPolicyWithHold("acme-latency-slo", ctrlTestPlatform, true),
	)
	got, err := r.sloHoldWindows(context.Background(), p)
	if err != nil {
		t.Fatalf("sloHoldWindows: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("two engaged holds must render one window, got %d", len(got))
	}
}

func readSyncWindows(t *testing.T, r *PlatformReconciler, name string) []interface{} {
	t.Helper()
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: argoCDNamespace, Name: name}, ap); err != nil {
		t.Fatalf("get AppProject: %v", err)
	}
	windows, _, err := unstructured.NestedSlice(ap.Object, "spec", "syncWindows")
	if err != nil {
		t.Fatalf("read syncWindows: %v", err)
	}
	return windows
}

// The round trip that matters: engaging a hold puts the window on the
// AppProject, and clearing it takes the window off — both through the one writer.
func TestEnsureAppProjectRendersAndRemovesTheHold(t *testing.T) {
	p := newHoldPlatform()
	sp := sloPolicyWithHold("acme-slo", ctrlTestPlatform, true)
	r := newHoldReconciler(t, p, sp)

	if err := r.ensureAppProject(context.Background(), p); err != nil {
		t.Fatalf("ensureAppProject with an engaged hold: %v", err)
	}
	windows := readSyncWindows(t, r, ctrlTestPlatform)
	if len(windows) != 1 || !isSLOHoldWindow(windows[0].(map[string]interface{})) {
		t.Fatalf("an engaged hold must render a deny syncWindow, got %v", windows)
	}

	// Clear the hold and reconcile again. This is the path that would silently
	// leave a tenant blocked forever if the spec were only ever added to.
	sp.Status.HoldEngagedAt = nil
	if err := r.Status().Update(context.Background(), sp); err != nil {
		t.Fatalf("clear hold: %v", err)
	}
	if err := r.ensureAppProject(context.Background(), p); err != nil {
		t.Fatalf("ensureAppProject after release: %v", err)
	}
	if windows := readSyncWindows(t, r, ctrlTestPlatform); len(windows) != 0 {
		t.Errorf("releasing the hold must remove the deny syncWindow, got %v", windows)
	}
}

// A Platform with no SLOPolicy at all must render an AppProject with no
// syncWindows key — the overwhelmingly common case, and the one where an
// accidental empty-list key would show up as spurious drift in ArgoCD.
func TestEnsureAppProjectOmitsSyncWindowsWithoutAHold(t *testing.T) {
	p := newHoldPlatform()
	r := newHoldReconciler(t, p)
	if err := r.ensureAppProject(context.Background(), p); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: argoCDNamespace, Name: ctrlTestPlatform}, ap); err != nil {
		t.Fatalf("get AppProject: %v", err)
	}
	if _, found, _ := unstructured.NestedSlice(ap.Object, "spec", "syncWindows"); found {
		t.Error("an unheld tenant's AppProject must carry no syncWindows key at all")
	}
}

// The mapper is what makes a hold land promptly instead of waiting for a resync
// the operator may not even be running.
func TestSLOPolicyToPlatformMapping(t *testing.T) {
	got := sloPolicyToPlatform(context.Background(), sloPolicyWithHold("acme-slo", ctrlTestPlatform, true))
	if len(got) != 1 {
		t.Fatalf("want one reconcile request, got %d", len(got))
	}
	if got[0].Namespace != "tenants-acme" || got[0].Name != "acme" {
		t.Errorf("mapped to %s/%s, want tenants-acme/acme", got[0].Namespace, got[0].Name)
	}

	if r := sloPolicyToPlatform(context.Background(), &platformv1alpha1.Platform{}); r != nil {
		t.Errorf("a non-SLOPolicy object must map to nothing, got %v", r)
	}
	if r := sloPolicyToPlatform(context.Background(), &governancev1alpha1.SLOPolicy{}); r != nil {
		t.Errorf("an SLOPolicy with no platformRef must map to nothing, got %v", r)
	}
}

// TestEnsureAppProjectScopesTheTenant pins the four fields that decide what a
// tenant's ArgoCD Applications may deploy, and where.
//
// The AppProject is the tenant's deploy boundary, and only its syncWindows were
// asserted — the rollout hold has tests either side of it, while the scoping it
// sits on had none. Every field here fails silently if wrong: Argo accepts the
// project, Applications sync, and the boundary is simply wider than intended.
//
// This reconciler writes the whole spec on every tick (single-writer, see the
// comment on ensureAppProject), so these are asserted together rather than one
// per test: a rewrite that drops a field is the realistic failure, and reading
// them from one rendered object is what catches it.
func TestEnsureAppProjectScopesTheTenant(t *testing.T) {
	p := newHoldPlatform()
	r := newHoldReconciler(t, p)
	if err := r.ensureAppProject(context.Background(), p); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}

	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
		t.Fatalf("get AppProject: %v", err)
	}

	// destinations — the namespace half is the tenant boundary. A "*" here, or a
	// second unscoped entry, lets this tenant's Applications deploy into any
	// namespace on the cluster including another tenant's.
	dests, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinations")
	if len(dests) != 1 {
		t.Fatalf("namespace-tier AppProject must have exactly one destination, got %d: %v", len(dests), dests)
	}
	d, _ := dests[0].(map[string]interface{})
	if got := d["namespace"]; got != PlatformNamespace(p) {
		t.Errorf("destination namespace = %v, want %q — this is the field that keeps a tenant's "+
			"Applications inside its own namespace", got, PlatformNamespace(p))
	}
	if got := d["server"]; got != "https://kubernetes.default.svc" {
		t.Errorf("destination server = %v, want the in-cluster server", got)
	}

	// clusterResourceWhitelist — empty is the namespace tier's whole claim:
	// tenant apps are namespaced-only. A wildcard entry here would let a tenant
	// Application create ClusterRoles and CRDs, which is cluster-wide escalation
	// from inside a namespace-scoped tenancy.
	crw, found, _ := unstructured.NestedSlice(ap.Object, "spec", "clusterResourceWhitelist")
	if found && len(crw) != 0 {
		t.Errorf("clusterResourceWhitelist = %v, want empty at the namespace tier — any entry lets a "+
			"tenant Application create cluster-scoped objects", crw)
	}

	// sourceRepos — where the manifests may come from. A "*" would let a tenant
	// point an Application at any repository, which is arbitrary manifest
	// execution under this project's destination and RBAC.
	repos, _, _ := unstructured.NestedStringSlice(ap.Object, "spec", "sourceRepos")
	if len(repos) == 0 {
		t.Fatal("sourceRepos is empty — the project would accept no source at all")
	}
	for _, repo := range repos {
		if repo == "*" {
			t.Errorf("sourceRepos contains \"*\" — a tenant could sync manifests from any repository")
		}
	}
	// namespaceResourceBlacklist — the deny half, held by assertTenantDenyList.
	assertTenantDenyList(t, ap)

	// The whitelist must NOT be narrowed to a kind list: that is the option that
	// breaks ordinary app deployment, and it fails at admission naming a kind
	// rather than a policy.
	allowed, _, _ := unstructured.NestedSlice(ap.Object, "spec", "namespaceResourceWhitelist")
	if len(allowed) != 1 {
		t.Fatalf("namespaceResourceWhitelist should be the single {*,*} entry, got %v", allowed)
	}
	if a, _ := allowed[0].(map[string]interface{}); a["group"] != "*" || a["kind"] != "*" {
		t.Errorf("namespaceResourceWhitelist = %v, want {*,*} — tenants deploy arbitrary app resources "+
			"and the deny list is what carries the boundary", allowed)
	}

	wantRepos := map[string]bool{
		"https://github.com/nanohype/*":                      true,
		"oci://ghcr.io/nanohype/eks-agent-platform/charts/*": true,
	}
	for _, repo := range repos {
		if !wantRepos[repo] {
			t.Errorf("unexpected sourceRepo %q — widening this is how a tenant reaches manifests "+
				"outside the org", repo)
		}
	}
}

// TestEnsureAppProjectDeniesTheSameKindsOnTheVClusterTier: the deny list is the
// project's, so it binds an Application whichever destination it syncs to,
// the vcluster tier's virtual cluster among them. A vcluster Platform's
// project carries the same list as a namespace one. It admits no cluster-scoped
// kind, which Argo CD would let an Application write on the host as well as in
// the vcluster, and not the vcluster chart's repository, which syncs through a
// project of its own.
func TestEnsureAppProjectDeniesTheSameKindsOnTheVClusterTier(t *testing.T) {
	p := newHoldPlatform()
	p.Spec.Isolation = isolationVCluster
	r := newHoldReconciler(t, p)
	r.VClusterCfg = VClusterConfig{ChartRepoURL: "https://charts.loft.sh", ChartVersion: "0.36.1"}
	if err := r.ensureAppProject(context.Background(), p); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
		t.Fatalf("get AppProject: %v", err)
	}
	dests, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinations")
	servers := make([]string, 0, len(dests))
	for _, raw := range dests {
		d, _ := raw.(map[string]interface{})
		s, _ := d["server"].(string)
		servers = append(servers, s)
	}
	if !slices.Contains(servers, vclusterInClusterServer(p)) {
		t.Fatalf("the vcluster tier's project has no destination for its virtual cluster, %s: %v", vclusterInClusterServer(p), servers)
	}
	assertTenantDenyList(t, ap)
	// Every cluster-scoped kind, and only as one wildcard entry: the project's
	// one destination is the tenant's own vcluster, so whatever a tenant
	// Application ships there stays inside it.
	crw, _, _ := unstructured.NestedSlice(ap.Object, "spec", "clusterResourceWhitelist")
	wantCRW := []interface{}{map[string]interface{}{"group": "*", "kind": "*"}}
	if !reflect.DeepEqual(crw, wantCRW) {
		t.Errorf("the vcluster tier's project admits cluster-scoped kinds %v, want every kind as %v", crw, wantCRW)
	}
	if len(dests) != 1 {
		t.Errorf("the vcluster tier's project has %d destinations %v; it admits every cluster-scoped kind only because its one destination is the tenant's vcluster", len(dests), dests)
	}
	repos, _, _ := unstructured.NestedStringSlice(ap.Object, "spec", "sourceRepos")
	if slices.Contains(repos, r.VClusterCfg.ChartRepoURL) {
		t.Errorf("the vcluster tier's project admits the vcluster chart's repository %s: %v", r.VClusterCfg.ChartRepoURL, repos)
	}
}

// assertTenantDenyList holds a Platform AppProject's namespaceResourceBlacklist
// to the groups a tenant's Application may not write, whole, and to
// nothing else. Then it reads the list as Argo CD does, so what it promises is
// held directly: the gateway's kinds, Cilium's and External Secrets' are
// refused, and a NetworkPolicy, the ingress a tenant chart ships, and a
// tenant's own Secret stay creatable.
func assertTenantDenyList(t *testing.T, ap *unstructured.Unstructured) {
	t.Helper()
	denied, _, _ := unstructured.NestedSlice(ap.Object, "spec", "namespaceResourceBlacklist")
	got := make([]string, 0, len(denied))
	for _, raw := range denied {
		e, _ := raw.(map[string]interface{})
		got = append(got, fmt.Sprintf("%v/%v", e["group"], e["kind"]))
	}
	want := []string{"*.external-secrets.io/*", "aigateway.envoyproxy.io/*", "cilium.io/*", "external-secrets.io/*",
		"gateway.envoyproxy.io/*", "gateway.networking.k8s.io/*"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("namespaceResourceBlacklist = %v, want %v: each operator- or cluster-owned group whole, and nothing "+
			"else, since every entry refuses a kind some tenant application may ship", got, want)
	}

	routes := "a tenant Application could create a route naming another tenant's Gateway as parentRef"
	secrets := "it reaches Secrets Manager with the External Secrets controller's role, another tenant's secrets included"
	for _, c := range []struct {
		group, kind string
		refused     bool
		why         string
	}{
		{"gateway.networking.k8s.io", "HTTPRoute", true, routes},
		{"aigateway.envoyproxy.io", "AIGatewayRoute", true, routes},
		{"gateway.envoyproxy.io", "EnvoyProxy", true, "a tenant Application could restyle its Gateway's proxy"},
		{"gateway.envoyproxy.io", "BackendTrafficPolicy", true, "a tenant Application could rewrite a rate limit"},
		{"cilium.io", "CiliumNetworkPolicy", true, "a tenant Application could widen the operator's network policies, or narrow them with deny rules"},
		{"cilium.io", "CiliumEnvoyConfig", true, "a tenant Application could reconfigure the proxy Cilium runs for its pods"},
		{"external-secrets.io", "ExternalSecret", true, secrets},
		{"external-secrets.io", "SecretStore", true, "with no auth of its own " + secrets},
		{"external-secrets.io", "PushSecret", true, secrets},
		{"generators.external-secrets.io", "ECRAuthorizationToken", true, "a generator " + secrets},
		{"generators.external-secrets.io", "STSSessionToken", true, "a generator " + secrets},
		{"", "Secret", false, "a tenant's application ships its own Secret"},
		{"networking.k8s.io", "NetworkPolicy", false, "the tenant chart ships its own, declaring the ingress its application serves"},
		{"networking.k8s.io", "Ingress", false, "a tenant's application ships its own Ingress"},
		{"apps", "Deployment", false, "a tenant deploys its application"},
		{"", "Service", false, "a tenant's application ships its own Service"},
	} {
		if got := argoCDRefuses(denied, c.group, c.kind); got != c.refused {
			t.Errorf("the project refuses %s.%s = %v, want %v: %s", c.kind, c.group, got, c.refused, c.why)
		}
	}
}

// argoCDRefuses reports whether a project's namespaceResourceBlacklist refuses
// kind in group, matching as Argo CD does: an entry refuses a resource when its
// kind, then its group, each match as a glob.
func argoCDRefuses(blacklist []interface{}, group, kind string) bool {
	for _, raw := range blacklist {
		e, _ := raw.(map[string]interface{})
		g, _ := e["group"].(string)
		k, _ := e["kind"].(string)
		kindMatches, _ := path.Match(k, kind)
		groupMatches, _ := path.Match(g, group)
		if kindMatches && groupMatches {
			return true
		}
	}
	return false
}
