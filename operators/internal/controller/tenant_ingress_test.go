/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// The tenant boundary is two policies, and this pins the second one.
//
// A NetworkPolicy that omits Ingress from PolicyTypes does not deny ingress —
// it says nothing about ingress, which reads identically to a correct policy
// and differs in exactly the way that matters. This policy selects every pod in
// the namespace, and it is the only one the operator writes that holds the
// tenant's own application pods at ingress.
func TestTenantIngressPolicyDeniesByDefault(t *testing.T) {
	scraper := MetricsScraper{Namespace: "otel-agent"}
	np := renderTenantIngress(t, &PlatformReconciler{TenantMetricsScrapers: []MetricsScraper{scraper}})

	// Naming the Ingress policy type is what makes this a deny rather than a
	// silence. Without it every rule below is decoration.
	var hasIngressType bool
	for _, pt := range np.Spec.PolicyTypes {
		if pt == networkingv1.PolicyTypeIngress {
			hasIngressType = true
		}
	}
	if !hasIngressType {
		t.Error("tenant-ingress omits PolicyTypes: Ingress, so it restricts no ingress at all")
	}

	// Namespace-wide: an empty PodSelector is every pod, which is the point —
	// the tenant's own application pods are the ones nothing else covers.
	if len(np.Spec.PodSelector.MatchLabels) != 0 || len(np.Spec.PodSelector.MatchExpressions) != 0 {
		t.Errorf("tenant-ingress selects %v, not every pod in the namespace", np.Spec.PodSelector)
	}

	// Two allows, and no more. Each one is a path that fails silently when
	// absent, which is why they are named rather than left to the tenant chart.
	if len(np.Spec.Ingress) != 2 {
		t.Fatalf("tenant-ingress carries %d rules, want the gateway's and the scrapers': %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	// No NamespaceSelector means this namespace. Scoped to the gateway port: an
	// application pod may reach its own Envoy, and the egress rule that lets it
	// send is useless without this.
	gateway := np.Spec.Ingress[0]
	if !reflect.DeepEqual(gateway.From, []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}) ||
		!reflect.DeepEqual(policyPorts(gateway.Ports), []string{"8080/TCP"}) {
		t.Errorf("tenant-ingress admits %+v, want the namespace's own pods to the gateway on 8080 over TCP alone; "+
			"without it model calls time out against a Gateway reporting healthy", gateway)
	}
	if got := scrapersAdmitted(t, np.Spec.Ingress[1]); !reflect.DeepEqual(got, []MetricsScraper{scraper}) {
		t.Errorf("tenant-ingress admits scrapes from %+v, want the scraper it was given, %+v; a metrics "+
			"scrape is ingress, and blocking it reads as a quiet workload rather than a blocked one", got, scraper)
	}
}

// The scrapers the chart lists are the ones admitted, each as it is written:
// an entry with pod labels admits only the pods in its namespace that carry
// them, not the namespace. Two that name one namespace stay two, since one peer
// for both would admit pods that neither names.
func TestTenantIngressPolicyAdmitsEachScraperAsItIsListed(t *testing.T) {
	scrapers := []MetricsScraper{
		{Namespace: "monitoring"},
		{Namespace: "otel-agent", PodLabels: map[string]string{
			"app.kubernetes.io/name":     "otel-agent",
			"app.kubernetes.io/instance": "node",
		}},
		{Namespace: "otel-agent", PodLabels: map[string]string{"app.kubernetes.io/name": "target-allocator"}},
	}
	np := renderTenantIngress(t, &PlatformReconciler{TenantMetricsScrapers: scrapers})

	if len(np.Spec.Ingress) != 2 {
		t.Fatalf("tenant-ingress carries %d rules, want the gateway's and one for every scraper: %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	scrape := np.Spec.Ingress[1]
	if got := scrapersAdmitted(t, scrape); !reflect.DeepEqual(got, scrapers) {
		t.Errorf("tenant-ingress admits %+v, want %+v", got, scrapers)
	}
	// Any port: a tenant workload's metrics port is its own chart's business,
	// and naming one here would refuse every scrape of any other.
	if len(scrape.Ports) != 0 {
		t.Errorf("the scrape rule names ports %+v; the operator cannot know a tenant's metrics port", scrape.Ports)
	}
}

// A scraper that lists ports is admitted on those alone, in a rule of its own:
// folded into the rule of a scraper that lists none, its ports would narrow
// that scraper too. The scrapers that list none keep one rule, on every port,
// ahead of the rest whatever order the list gives.
func TestTenantIngressPolicyHoldsAScraperToItsPorts(t *testing.T) {
	everyPort := MetricsScraper{Namespace: "monitoring"}
	held := MetricsScraper{
		Namespace: "otel-agent",
		PodLabels: map[string]string{"app.kubernetes.io/name": "otel-agent"},
		Ports:     []intstr.IntOrString{intstr.FromInt32(19001), intstr.FromString("metrics")},
	}
	np := renderTenantIngress(t, &PlatformReconciler{TenantMetricsScrapers: []MetricsScraper{held, everyPort}})

	if len(np.Spec.Ingress) != 3 {
		t.Fatalf("tenant-ingress carries %d rules, want the gateway's, one on every port and one for the scraper that lists ports: %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	if got := scrapersAdmitted(t, np.Spec.Ingress[1]); !reflect.DeepEqual(got, []MetricsScraper{everyPort}) || len(np.Spec.Ingress[1].Ports) != 0 {
		t.Errorf("the every-port rule admits %+v on ports %+v, want %+v on every port", got, np.Spec.Ingress[1].Ports, everyPort)
	}
	rule := np.Spec.Ingress[2]
	want := []MetricsScraper{{Namespace: held.Namespace, PodLabels: held.PodLabels}}
	if got := scrapersAdmitted(t, rule); !reflect.DeepEqual(got, want) {
		t.Errorf("the ports rule admits %+v, want %+v alone", got, want)
	}
	ports := make([]string, 0, len(rule.Ports))
	for _, p := range rule.Ports {
		if p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP || p.Port == nil || p.EndPort != nil {
			t.Fatalf("port %+v is not one TCP port", p)
		}
		ports = append(ports, p.Port.String())
	}
	if !reflect.DeepEqual(ports, []string{"19001", "metrics"}) {
		t.Errorf("the ports rule admits ports %v, want [19001 metrics]", ports)
	}
}

// Two scrapers that list ports get a rule each. Folded into one rule, the
// rule's ports would admit each of its peers, so each scraper would reach the
// ports the other lists. With no scraper on every port, no every-port rule is
// rendered either, since a rule with no source admits every source.
func TestTenantIngressPolicyKeepsEachScraperToItsOwnPorts(t *testing.T) {
	prometheus := MetricsScraper{Namespace: "monitoring", Ports: []intstr.IntOrString{intstr.FromInt32(9090)}}
	otel := MetricsScraper{
		Namespace: "otel-agent",
		PodLabels: map[string]string{"app.kubernetes.io/name": "otel-agent"},
		Ports:     []intstr.IntOrString{intstr.FromString("metrics")},
	}
	np := renderTenantIngress(t, &PlatformReconciler{TenantMetricsScrapers: []MetricsScraper{prometheus, otel}})

	if len(np.Spec.Ingress) != 3 {
		t.Fatalf("tenant-ingress carries %d rules, want the gateway's and one for each scraper: %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	for i, s := range []MetricsScraper{prometheus, otel} {
		rule := np.Spec.Ingress[1+i]
		want := []MetricsScraper{{Namespace: s.Namespace, PodLabels: s.PodLabels}}
		if got := scrapersAdmitted(t, rule); !reflect.DeepEqual(got, want) {
			t.Errorf("rule %d admits %+v, want %+v alone", 1+i, got, want)
		}
		ports := make([]string, 0, len(rule.Ports))
		for _, p := range rule.Ports {
			if p.Port == nil {
				t.Fatalf("rule %d carries a port with no number or name: %+v", 1+i, p)
			}
			ports = append(ports, p.Port.String())
		}
		if want := []string{s.Ports[0].String()}; !reflect.DeepEqual(ports, want) {
			t.Errorf("rule %d admits ports %v, want %v alone", 1+i, ports, want)
		}
	}
}

// An empty list renders no scrape rule, never a rule with no source: a rule
// that names no peer admits every source, so an empty list would otherwise
// open every Platform namespace to the whole cluster. main.go refuses an empty
// list at startup; this holds a reconciler constructed without one.
func TestTenantIngressPolicyWithNoScrapersAdmitsNoScrape(t *testing.T) {
	np := renderTenantIngress(t, &PlatformReconciler{})

	if len(np.Spec.Ingress) != 1 {
		t.Fatalf("tenant-ingress with no scrapers carries %d rules, want the gateway's alone: %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	for _, rule := range np.Spec.Ingress {
		if len(rule.From) == 0 {
			t.Errorf("tenant-ingress carries a rule with no source, which admits every source: %+v", rule)
		}
	}
}

// A changed list replaces the one rendered before rather than adding to it:
// the catalog moving its scraper out of a namespace takes that namespace's
// admission away.
func TestTenantIngressPolicyFollowsAChangedList(t *testing.T) {
	s := fleetScheme(t)
	p := readyPlatformIn()
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p).Build()

	before := &PlatformReconciler{Client: cl, Scheme: s, TenantMetricsScrapers: []MetricsScraper{{Namespace: "monitoring"}}}
	if err := before.ensureTenantIngressPolicy(context.Background(), p); err != nil {
		t.Fatalf("ensureTenantIngressPolicy: %v", err)
	}
	after := []MetricsScraper{{Namespace: "otel-agent"}}
	np := renderTenantIngress(t, &PlatformReconciler{Client: cl, Scheme: s, TenantMetricsScrapers: after}, p)

	if len(np.Spec.Ingress) != 2 {
		t.Fatalf("after the list changed, tenant-ingress carries %d rules, want the gateway's and the new list's: %+v", len(np.Spec.Ingress), np.Spec.Ingress)
	}
	if got := scrapersAdmitted(t, np.Spec.Ingress[1]); !reflect.DeepEqual(got, after) {
		t.Errorf("after the list changed, tenant-ingress admits %+v, want %+v alone", got, after)
	}
}

// renderTenantIngress runs ensureTenantIngressPolicy and reads the policy
// back. A reconciler with no Client gets a fake one, over a Platform of its
// own unless one is given.
func renderTenantIngress(t *testing.T, r *PlatformReconciler, platform ...*platformv1alpha1.Platform) networkingv1.NetworkPolicy {
	t.Helper()
	p := readyPlatformIn()
	if len(platform) > 0 {
		p = platform[0]
	}
	if r.Client == nil {
		r.Scheme = fleetScheme(t)
		r.Client = fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(p).Build()
	}
	if err := r.ensureTenantIngressPolicy(context.Background(), p); err != nil {
		t.Fatalf("ensureTenantIngressPolicy: %v", err)
	}
	var np networkingv1.NetworkPolicy
	key := types.NamespacedName{Namespace: PlatformNamespace(p), Name: "tenant-ingress"}
	if err := r.Get(context.Background(), key, &np); err != nil {
		t.Fatalf("tenant-ingress not created: %v", err)
	}
	return np
}

// scrapersAdmitted reads a rule's peers back into the scrapers they admit,
// failing on a peer that is not one MetricsScraper's: a namespace selector by
// name, with or without pod labels, and nothing else.
func scrapersAdmitted(t *testing.T, rule networkingv1.NetworkPolicyIngressRule) []MetricsScraper {
	t.Helper()
	out := make([]MetricsScraper, 0, len(rule.From))
	for _, peer := range rule.From {
		if peer.IPBlock != nil || peer.NamespaceSelector == nil ||
			len(peer.NamespaceSelector.MatchExpressions) != 0 || len(peer.NamespaceSelector.MatchLabels) != 1 {
			t.Fatalf("peer %+v is not a scraper's: it must select one namespace by name and nothing else", peer)
		}
		s := MetricsScraper{Namespace: peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]}
		if peer.PodSelector != nil {
			if len(peer.PodSelector.MatchExpressions) != 0 || len(peer.PodSelector.MatchLabels) == 0 {
				t.Fatalf("peer %+v selects pods other than by the labels a scraper lists", peer)
			}
			s.PodLabels = peer.PodSelector.MatchLabels
		}
		out = append(out, s)
	}
	return out
}

// A read-only root filesystem is only usable alongside somewhere to write, so
// the two are asserted together. Pod Security's "restricted" profile does not
// require readOnlyRootFilesystem, which is why the namespace label alone left
// the pods executing untrusted tool calls with a writable root while the
// operator's own pod had one — the hardening was inverted relative to the trust
// each deserves.
func TestSandboxContainerSecurityContextIsReadOnlyAndHasSomewhereToWrite(t *testing.T) {
	sc := sandboxContainerSecurityContext()
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Error("sandbox containers run untrusted agent code with a writable root filesystem")
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Error("sandbox containers allow privilege escalation")
	}

	// The tenant's own long-running image keeps a writable root deliberately:
	// this repo has no contract with it, and a hardening measure that stops an
	// arbitrary image from starting is one an operator disables wholesale.
	if fleet := restrictedContainerSecurityContext(); fleet.ReadOnlyRootFilesystem != nil {
		t.Error("the fleet profile now forces a read-only root on the tenant's own image; that is a different decision and needs its own opt-out")
	}

	// The paths this operator may name for an ARBITRARY image are the two it
	// already owns. Everything else is a fact about the image, and deriving one
	// image's layout and applying it to another is how a read-only root becomes
	// a workload that cannot start — the first version of this helper mounted
	// /home/worker for the tenant-supplied AgentSandbox image too, where it is a
	// guess.
	base := sandboxWritableMounts()
	got := map[string]string{}
	for _, m := range base {
		got[m.MountPath] = m.Name
	}
	for _, want := range []string{"/workspace", "/tmp"} {
		if _, ok := got[want]; !ok {
			t.Errorf("no writable mount at %s; with a read-only root a write there fails inside the tool call", want)
		}
	}
	if _, ok := got["/home/worker"]; ok {
		t.Error("/home/worker is mounted for every sandbox; it is the sandbox-worker image's HOME and a guess for any tenant image")
	}

	// A caller that KNOWS its image adds to that set.
	withHome := sandboxWritableMounts("/home/worker")
	if len(withHome) != len(base)+1 {
		t.Errorf("declaring an extra path yielded %d mounts, want %d", len(withHome), len(base)+1)
	}

	// Volumes and mounts have to agree, or the pod does not start.
	vols := sandboxWritableVolumes("/home/worker")
	if len(vols) != len(withHome) {
		t.Fatalf("%d mount(s) against %d volume(s)", len(withHome), len(vols))
	}
	names := map[string]bool{}
	for _, v := range vols {
		if v.EmptyDir == nil {
			t.Errorf("writable volume %q is not an emptyDir; a sandbox that outlives its session is not single-use", v.Name)
		}
		names[v.Name] = true
	}
	for _, m := range withHome {
		if !names[m.Name] {
			t.Errorf("mount %q names no volume", m.Name)
		}
	}

	// A duplicate declaration must not produce two volumes with one name.
	if dup := sandboxWritableVolumes("/tmp", "/tmp"); len(dup) != len(base) {
		t.Errorf("a duplicate path produced %d volumes, want %d", len(dup), len(base))
	}

	// A tenant-declared path has to render an RFC-1123 volume name.
	isRFC1123Char := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-'
	}
	for _, v := range sandboxWritableVolumes("/var/cache/tool_x") {
		for _, r := range v.Name {
			if !isRFC1123Char(r) {
				t.Errorf("volume name %q carries %q, which the API server rejects", v.Name, r)
			}
		}
	}
}
