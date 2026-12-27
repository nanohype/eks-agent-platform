/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// mgwScheme knows the operator's own kinds. The generated Gateway-API and Envoy
// AI Gateway resources are written as unstructured, which the fake client
// accepts without their types being registered — so these tests exercise the
// rendered shapes directly.
func mgwScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := platformv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := agentsv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// readyPlatform returns a client holding a Platform in the phase the gateway
// reconciler requires before it will render anything.
func readyPlatform(t *testing.T, s *runtime.Scheme) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(s).WithObjects(readyTestPlatform()).Build()
}

// readyTestPlatform is the Platform readyPlatform seeds.
func readyTestPlatform() *platformv1alpha1.Platform {
	p := newPlatform(ctrlTestPlatform, "team")
	p.Namespace = ctrlTestNS
	p.Status.Phase = phaseReady
	return p
}

// setGatewayProgrammed writes the Programmed condition Envoy Gateway would put
// on the rendered Gateway, at the Gateway's current generation.
func setGatewayProgrammed(t *testing.T, cl client.Client, status, reason string) {
	t.Helper()
	gw := getRendered(t, cl, gatewayAPIGV, "Gateway", ctrlTestPlatform+"-gateway")
	setGatewayCondition(t, cl, gw, status, reason, gw.GetGeneration())
}

func setGatewayCondition(t *testing.T, cl client.Client, gw *unstructured.Unstructured, status, reason string, observed int64) {
	t.Helper()
	cond := map[string]any{
		"type":               "Programmed",
		"status":             status,
		"reason":             reason,
		"message":            "set by test",
		"observedGeneration": observed,
	}
	if err := unstructured.SetNestedSlice(gw.Object, []any{cond}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(context.Background(), gw); err != nil {
		t.Fatalf("write Gateway status: %v", err)
	}
}

// getRendered fetches one generated resource by kind and name from the tenant
// namespace, failing the test if it was never written.
func getRendered(t *testing.T, cl client.Client, gv schema.GroupVersion, kind, name string) *unstructured.Unstructured {
	t.Helper()
	o := &unstructured.Unstructured{}
	o.SetGroupVersionKind(gv.WithKind(kind))
	key := types.NamespacedName{Namespace: "tenants-" + ctrlTestPlatform, Name: name}
	if err := cl.Get(context.Background(), key, o); err != nil {
		t.Fatalf("get %s %s: %v", kind, name, err)
	}
	return o
}

func TestGatewayLabels(t *testing.T) {
	l := gatewayLabels(ctrlTestPlatform)
	if l[LabelPlatform] != ctrlTestPlatform || l["app.kubernetes.io/managed-by"] != "eks-agent-platform" {
		t.Errorf("gatewayLabels: %v", l)
	}
	r := routeLabels(ctrlTestPlatform, "anthropic")
	if r[LabelModelFamily] != "anthropic" || r[LabelPlatform] != ctrlTestPlatform {
		t.Errorf("routeLabels: %v", r)
	}
}

func TestModelGatewayResolvePlatform(t *testing.T) {
	s := mgwScheme(t)
	p := newPlatform(ctrlTestPlatform, "team")
	p.Status.Phase = phaseReady
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p).Build()
	r := &ModelGatewayReconciler{Client: cl, Scheme: s}

	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: p.Namespace},
		Spec:       agentsv1alpha1.ModelGatewaySpec{PlatformRef: commonv1alpha1.LocalRef{Name: ctrlTestPlatform}},
	}
	got, err := r.resolvePlatform(context.Background(), mg)
	if err != nil || got.Name != ctrlTestPlatform {
		t.Fatalf("resolvePlatform: got (%v, %v)", got, err)
	}

	mg.Spec.PlatformRef.Name = "ghost"
	if _, err := r.resolvePlatform(context.Background(), mg); !errors.Is(err, errPlatformNotFound) {
		t.Fatalf("dangling ref must be errPlatformNotFound, got %v", err)
	}
}

// twoRouteGateway carries one plain foundation route with a rate limit and one
// using a cross-region inference profile.
func twoRouteGateway() *agentsv1alpha1.ModelGateway {
	return &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ctrlTestNS},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: ctrlTestPlatform},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "chat", ModelFamily: "anthropic", ModelID: "anthropic.claude-sonnet-4-6-v1:0", RateLimit: 60},
				{Name: "cheap", ModelFamily: "anthropic", ModelID: "anthropic.claude-haiku-4-5-v1:0", CrossRegionProfile: "us.anthropic.claude-haiku-4-5-v1:0"},
			},
		},
	}
}

func TestModelGatewayReconcileSelf(t *testing.T) {
	s := mgwScheme(t)

	t.Run("platform not found is pending", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).Build()
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
		res, err := r.reconcileSelf(context.Background(), twoRouteGateway())
		if err != nil || res.phase != phasePending {
			t.Fatalf("missing platform: got (%q, %v)", res.phase, err)
		}
	})

	t.Run("platform not ready is pending", func(t *testing.T) {
		p := newPlatform(ctrlTestPlatform, "team")
		p.Namespace = ctrlTestNS
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p).Build()
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
		res, err := r.reconcileSelf(context.Background(), twoRouteGateway())
		if err != nil || res.phase != phasePending {
			t.Fatalf("not-ready platform: got (%q, %v)", res.phase, err)
		}
	})

	// The Bedrock host and the signing region are both built from Region. An
	// empty one renders a Backend addressed to "bedrock-runtime..amazonaws.com",
	// which applies cleanly and fails only once traffic arrives — so it has to
	// fail here instead.
	t.Run("unset region refuses to render", func(t *testing.T) {
		cl := readyPlatform(t, s)
		r := &ModelGatewayReconciler{Client: cl, Scheme: s}
		if _, err := r.reconcileSelf(context.Background(), twoRouteGateway()); !errors.Is(err, errRegionUnset) {
			t.Fatalf("an unset region must be refused, got %v", err)
		}
	})

	t.Run("ready platform renders the gateway data plane", func(t *testing.T) {
		cl := readyPlatform(t, s)
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: "baseline-gr", GuardrailVersion: "1"}
		res, err := r.reconcileSelf(context.Background(), twoRouteGateway())
		if err != nil {
			t.Fatalf("reconcileSelf (ready): %v", err)
		}
		// Applied is not serving: until Envoy Gateway reports the Gateway
		// Programmed, the pass is Provisioning and publishes no endpoint.
		if res.phase != phaseProvisioning || res.endpoint != "" || len(res.routes) != 0 {
			t.Fatalf("an unprogrammed Gateway: got phase %q endpoint %q routes %v, want Provisioning with nothing published",
				res.phase, res.endpoint, res.routes)
		}
		setGatewayProgrammed(t, cl, "True", "Programmed")
		seedServingEnvoyPod(t, cl)
		res, err = r.reconcileSelf(context.Background(), twoRouteGateway())
		if err != nil {
			t.Fatalf("reconcileSelf (programmed): %v", err)
		}
		if res.phase != phaseReady {
			t.Errorf("phase: got %q want Ready", res.phase)
		}
		// Tenant workloads use this verbatim as their model client's base URL,
		// so the namespace and port are part of the contract, not cosmetics.
		want := "http://" + ctrlTestPlatform + "-gateway.tenants-" + ctrlTestPlatform + ".svc.cluster.local:8080"
		if res.endpoint != want {
			t.Errorf("endpoint: got %q want %q", res.endpoint, want)
		}
		if len(res.unguarded) != 0 {
			t.Errorf("anthropic-family routes carrying the baseline must not be reported unguarded, got %v", res.unguarded)
		}
	})
}

// TestModelGatewayEnvoyProxyIdentityAndService pins the two EnvoyProxy settings
// that carry the most weight.
//
// The ServiceAccount is what makes the gateway inherit the tenant's Bedrock
// identity: the Platform reconciler binds <platform>-gateway to the tenant role
// with a Pod Identity association, so the gateway needs no credential of its own
// and Bedrock still attributes every invocation to the tenant. It must not be
// tenant-runtime: in GatewayNamespace mode Envoy Gateway skips the whole data
// plane rather than run under a ServiceAccount it did not create.
//
// The Service type defaults to LoadBalancer, so leaving it unset provisions an
// AWS load balancer per Platform — billed hourly, idle, for a gateway only
// reachable in-cluster. The name pin is what keeps the endpoint predictable.
func TestModelGatewayEnvoyProxyIdentityAndService(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
	if _, err := r.reconcileSelf(context.Background(), twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}

	proxy := getRendered(t, cl, envoyGatewayGV, "EnvoyProxy", ctrlTestPlatform+"-gateway")
	sa, _, _ := unstructured.NestedString(proxy.Object, "spec", "provider", "kubernetes", "envoyServiceAccount", "name")
	if sa == tenantSAName {
		t.Errorf("envoyServiceAccount names %q: Envoy Gateway refuses to run a gateway under a ServiceAccount it did not create, "+
			"and would take over and delete one it did", tenantSAName)
	}
	// The name the Platform reconciler binds to the tenant role. Rendering any
	// other leaves the proxy with no Bedrock identity at all.
	if want := gatewayServiceAccountName(readyTestPlatform()); sa != want {
		t.Errorf("envoyServiceAccount: got %q want %q, the ServiceAccount bound to the tenant role", sa, want)
	}
	svcType, _, _ := unstructured.NestedString(proxy.Object, "spec", "provider", "kubernetes", "envoyService", "type")
	if svcType != "ClusterIP" {
		t.Errorf("envoyService type: got %q want ClusterIP — the default is LoadBalancer", svcType)
	}
	svcName, _, _ := unstructured.NestedString(proxy.Object, "spec", "provider", "kubernetes", "envoyService", "name")
	if svcName != ctrlTestPlatform+"-gateway" {
		t.Errorf("envoyService name: got %q — the endpoint is built from it", svcName)
	}

	// Envoy's default request buffer is 32KiB, which a long prompt exceeds.
	buf := getRendered(t, cl, envoyGatewayGV, "ClientTrafficPolicy", ctrlTestPlatform+"-gateway-buffer")
	limit, _, _ := unstructured.NestedString(buf.Object, "spec", "connection", "bufferLimit")
	if limit != clientBufferLimit {
		t.Errorf("bufferLimit: got %q want %q", limit, clientBufferLimit)
	}
}

// TestModelGatewayAttachment pins the references that put the rendered data
// plane into force, as distinct from its contents.
//
// Every assertion in TestModelGatewayEnvoyProxyIdentityAndService — the tenant
// ServiceAccount that carries Pod Identity, the ClusterIP that avoids an idle
// per-Platform load balancer, the raised request buffer — reads objects that
// only take effect because something points at them. Drop the Gateway's
// parametersRef and every one of those assertions still passes while Envoy
// Gateway provisions from GatewayClass defaults instead: the proxy runs under
// the default controller ServiceAccount rather than the tenant's, losing the
// tenant's Bedrock identity and cost attribution, and gets a LoadBalancer
// Service. Nothing errors — the Gateway applies, and the ModelGateway reports
// Ready.
//
// The policies are the same shape one level further out. A BackendTrafficPolicy
// whose targetRefs do not name the Gateway is structurally valid and enforces
// nothing; Envoy Gateway reports non-attachment only in the policy's own
// status.ancestors, which this operator never reads. That is the failure the
// rate-limit selector fix closed, arriving through the join above it.
func TestModelGatewayAttachment(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
	if _, err := r.reconcileSelf(context.Background(), twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	gwName := ctrlTestPlatform + "-gateway"

	// The Gateway must name the EnvoyProxy that was actually rendered, so the
	// reference is checked against the object rather than against a literal.
	proxy := getRendered(t, cl, envoyGatewayGV, "EnvoyProxy", gwName)
	gw := getRendered(t, cl, gatewayAPIGV, "Gateway", gwName)

	refKind, _, _ := unstructured.NestedString(gw.Object, "spec", "infrastructure", "parametersRef", "kind")
	refName, _, _ := unstructured.NestedString(gw.Object, "spec", "infrastructure", "parametersRef", "name")
	refGroup, _, _ := unstructured.NestedString(gw.Object, "spec", "infrastructure", "parametersRef", "group")
	if refKind != "EnvoyProxy" || refGroup != envoyGatewayGV.Group {
		t.Errorf("Gateway parametersRef: got %s/%s want %s/EnvoyProxy — the EnvoyProxy is inert unless referenced",
			refGroup, refKind, envoyGatewayGV.Group)
	}
	if refName != proxy.GetName() {
		t.Errorf("Gateway parametersRef name %q != rendered EnvoyProxy %q — the proxy settings do not apply",
			refName, proxy.GetName())
	}

	// A listener open to All admits a Route from any namespace onto this
	// tenant's Envoy, under the tenant's ServiceAccount and IAM role. Every
	// object this reconciler renders is same-namespace, so Same is sufficient.
	listeners, _, _ := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	if len(listeners) != 1 {
		t.Fatalf("want one listener, got %d", len(listeners))
	}
	l, _ := listeners[0].(map[string]any)
	from, _, _ := unstructured.NestedString(l, "allowedRoutes", "namespaces", "from")
	if from != "Same" {
		t.Errorf("listener allowedRoutes.namespaces.from = %q, want Same — All lets a foreign Route attach "+
			"and be proxied under this tenant's identity, bypassing its guardrail and rate limit", from)
	}

	// Both policies must target the Gateway by name, or they attach to nothing.
	for _, tc := range []struct{ kind, name string }{
		{"BackendTrafficPolicy", gwName + "-ratelimit"},
		{"ClientTrafficPolicy", gwName + "-buffer"},
	} {
		pol := getRendered(t, cl, envoyGatewayGV, tc.kind, tc.name)
		refs, _, _ := unstructured.NestedSlice(pol.Object, "spec", "targetRefs")
		if len(refs) != 1 {
			t.Errorf("%s targetRefs: got %d, want one naming the Gateway", tc.kind, len(refs))
			continue
		}
		ref, _ := refs[0].(map[string]any)
		kind, _ := ref["kind"].(string)
		name, _ := ref["name"].(string)
		if kind != "Gateway" || name != gw.GetName() {
			t.Errorf("%s targetRefs[0] = %s/%q, want Gateway/%q — a policy that targets nothing is valid "+
				"and enforces nothing", tc.kind, kind, name, gw.GetName())
		}
	}
}

// TestModelGatewayRouteMatchIsExact pins the match semantics the rate limit
// depends on.
//
// The route match emits an explicit type; the rate-limit clientSelector emits
// name and value only and relies on Envoy Gateway's exact default. Widening the
// match to a regular expression makes the route value an unanchored pattern, so
// a request whose model id merely contains a route name is routed and served
// while the selector — still exact — counts none of it. The route names in
// twoRouteGateway are chosen so one is a prefix of nothing, but a real tenant
// naming routes "chat" and "chat-pro" would silently uncap the wider one.
func TestModelGatewayRouteMatchIsExact(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
	if _, err := r.reconcileSelf(context.Background(), twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	for _, rule := range renderedRouteRules(t, cl) {
		m, _ := rule.(map[string]any)
		matches, _, _ := unstructured.NestedSlice(m, "matches")
		first, _ := matches[0].(map[string]any)
		headers, _, _ := unstructured.NestedSlice(first, "headers")
		h, _ := headers[0].(map[string]any)
		typ, _ := h["type"].(string)
		name, _ := h["name"].(string)
		if typ != "Exact" {
			t.Errorf("route match on %q has type %q, want Exact — a pattern match routes requests the "+
				"rate-limit selector will not count", name, typ)
		}
	}
}

// TestModelGatewayBedrockBackendEndpoint pins the upstream the gateway dials.
//
// The port is a second construction of a number that lives in
// platform_network_policy.go and cilium_egress.go, one for each network engine,
// where the gateway's Envoy pods are allowed egress to any address on TCP/443 —
// that rule plus the pod selector is the model boundary. Nothing in Go compares
// the three, so they are compared here.
func TestModelGatewayBedrockBackendEndpoint(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
	if _, err := r.reconcileSelf(context.Background(), twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	be := getRendered(t, cl, envoyGatewayGV, "Backend", ctrlTestPlatform+"-bedrock")
	eps, _, _ := unstructured.NestedSlice(be.Object, "spec", "endpoints")
	if len(eps) != 1 {
		t.Fatalf("want one Bedrock endpoint, got %d", len(eps))
	}
	ep, _ := eps[0].(map[string]any)
	host, _, _ := unstructured.NestedString(ep, "fqdn", "hostname")
	port, _, _ := unstructured.NestedInt64(ep, "fqdn", "port")
	if want := "bedrock-runtime.us-west-2.amazonaws.com"; host != want {
		t.Errorf("Bedrock hostname: got %q want %q", host, want)
	}
	if port != int64(bedrockHTTPSPort) {
		t.Errorf("Bedrock port: got %d want %d", port, bedrockHTTPSPort)
	}

	// The egress policies are the other half: the Backend names a port, and the
	// gateway's policy on each engine decides whether it may dial it. Compared as
	// rendered, because nothing in Go relates them — dial a port egress does not
	// allow and the call hangs to a timeout, which reads as a slow model rather
	// than as a misconfiguration.
	dialed := fmt.Sprintf("%d/TCP", bedrockHTTPSPort)
	bedrock := map[string]interface{}{"toEntities": []interface{}{"all"}, "toPorts": ciliumPorts(dialed)}
	if !slices.ContainsFunc(gatewayEgressCiliumRules(), func(rule interface{}) bool { return reflect.DeepEqual(rule, bedrock) }) {
		t.Errorf("the gateway's Cilium egress has no rule for %s to any address, but the Bedrock Backend dials that port — "+
			"the gateway would hang until the connection times out", dialed)
	}
	p := newPlatform(ctrlTestPlatform, "team")
	policies := newPolicyClient(t)
	if err := (&PlatformReconciler{Client: policies, NetworkEngine: "kubernetes"}).ensureGatewayEgressPolicy(context.Background(), p); err != nil {
		t.Fatalf("ensureGatewayEgressPolicy: %v", err)
	}
	if !slices.ContainsFunc(fetchPolicy(t, policies, p, "gateway-egress").Spec.Egress, func(rule networkingv1.NetworkPolicyEgressRule) bool {
		return len(rule.To) == 0 && slices.Equal(policyPorts(rule.Ports), []string{dialed})
	}) {
		t.Errorf("the gateway's standard egress has no rule for %s to any address, but the Bedrock Backend dials that port", dialed)
	}
}

// TestModelGatewayAnthropicRoute covers the foundation path: an Anthropic-family
// route gets the schema that preserves the model's native wire format, the
// cross-region inference profile becomes the upstream model id, and the
// baseline guardrail is attached as headers.
func TestModelGatewayAnthropicRoute(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: "baseline-gr", GuardrailVersion: "1"}
	if _, err := r.reconcileSelf(context.Background(), twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}

	// AWSAnthropic accepts native Anthropic Messages on /v1/messages; AWSBedrock
	// would force every caller through an OpenAI translation instead.
	be := getRendered(t, cl, aiGatewayGV, "AIServiceBackend", ctrlTestPlatform+"-chat")
	if name, _, _ := unstructured.NestedString(be.Object, "spec", "schema", "name"); name != "AWSAnthropic" {
		t.Errorf("anthropic route schema: got %q want AWSAnthropic", name)
	}

	// The gateway signs with the tenant's ambient Pod Identity credentials, so
	// the policy names a region and nothing else. A credentialsFile here would
	// mean a static key had been written somewhere.
	pol := getRendered(t, cl, aiGatewayGV, "BackendSecurityPolicy", ctrlTestPlatform+"-chat")
	if typ, _, _ := unstructured.NestedString(pol.Object, "spec", "type"); typ != "AWSCredentials" {
		t.Errorf("security policy type: got %q want AWSCredentials", typ)
	}
	if _, found, _ := unstructured.NestedMap(pol.Object, "spec", "awsCredentials", "credentialsFile"); found {
		t.Error("the gateway must use the ambient credential chain, not a stored credentials file")
	}

	rules := renderedRouteRules(t, cl)
	if len(rules) != 2 {
		t.Fatalf("want a rule per route, got %d", len(rules))
	}

	chat := ruleFor(t, rules, "chat")
	// modelNameOverride is what keeps real Bedrock model ids inside this CR
	// rather than scattered through tenant application config.
	if got := backendRefField(t, chat, "modelNameOverride"); got != "anthropic.claude-sonnet-4-6-v1:0" {
		t.Errorf("chat modelNameOverride: got %q", got)
	}

	cheap := ruleFor(t, rules, "cheap")
	if got := backendRefField(t, cheap, "modelNameOverride"); got != "us.anthropic.claude-haiku-4-5-v1:0" {
		t.Errorf("a route with a cross-region profile must send the profile upstream, got %q", got)
	}

	// Bedrock takes the guardrail as request headers, and `set` overwrites — so
	// a caller sending its own guardrail headers has them replaced. Dropping
	// this mutation would serve every request unguarded while still reporting
	// the route as reconciled.
	headers := backendRefHeaders(t, chat)
	if headers[guardrailIDHeader] != "baseline-gr" || headers[guardrailVersionHeader] != "1" {
		t.Errorf("guardrail headers: got %v", headers)
	}
}

// TestModelGatewayImportedRoute covers the imported-source path: the ARN is the
// upstream model, the schema falls back off the Anthropic wire format, no
// guardrail is attached (Bedrock inline guardrails are foundation-only), the
// route carries the source as its family label, and the route is reported as
// unguarded rather than served silently without one.
func TestModelGatewayImportedRoute(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	// A baseline guardrail is configured cluster-wide; an imported route cannot
	// carry it, so it must surface as unguarded.
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: "baseline-gr", GuardrailVersion: "1"}

	const arn = "arn:aws:bedrock:us-west-2:123456789012:imported-model/abc123"
	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ctrlTestNS},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: ctrlTestPlatform},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "oss", ModelSource: agentsv1alpha1.ModelSourceImported, ModelID: arn},
			},
		},
	}

	res, err := r.reconcileSelf(context.Background(), mg)
	if err != nil {
		t.Fatalf("reconcileSelf (imported): %v", err)
	}
	// Rendered but not yet programmed: the unguarded route is still reported,
	// because the routes were walked.
	if !res.routesRendered() {
		t.Errorf("phase: got %q want the routes rendered", res.phase)
	}
	if want := []unguardedRoute{{route: "oss", gap: gapImportedModel}}; !reflect.DeepEqual(res.unguarded, want) {
		t.Fatalf("an imported route with a baseline guardrail must be reported as an imported model, got %v want %v", res.unguarded, want)
	}

	be := getRendered(t, cl, aiGatewayGV, "AIServiceBackend", ctrlTestPlatform+"-oss")
	// An imported open-weight model is not Anthropic-shaped.
	if name, _, _ := unstructured.NestedString(be.Object, "spec", "schema", "name"); name != "AWSBedrock" {
		t.Errorf("imported route schema: got %q want AWSBedrock", name)
	}
	if be.GetLabels()[LabelModelFamily] != string(agentsv1alpha1.ModelSourceImported) {
		t.Errorf("imported route family label: got %q want imported", be.GetLabels()[LabelModelFamily])
	}

	rule := ruleFor(t, renderedRouteRules(t, cl), "oss")
	if got := backendRefField(t, rule, "modelNameOverride"); got != arn {
		t.Errorf("imported modelNameOverride: got %q want the ARN", got)
	}
	if len(backendRefHeaders(t, rule)) != 0 || len(backendRefBody(t, rule)) != 0 {
		t.Error("an imported route must carry no guardrail, in its headers or its body")
	}
}

// TestModelGatewayRateLimit covers that a limit reaches the policy as a
// per-route rule, and that clearing every limit removes the policy rather than
// leaving the old one enforcing.
func TestModelGatewayRateLimit(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
	ctx := context.Background()

	if _, err := r.reconcileSelf(ctx, twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	pol := getRendered(t, cl, envoyGatewayGV, "BackendTrafficPolicy", ctrlTestPlatform+"-gateway-ratelimit")
	rules, _, _ := unstructured.NestedSlice(pol.Object, "spec", "rateLimit", "local", "rules")
	// Only "chat" sets a limit; "cheap" must not get an unrequested one.
	if len(rules) != 1 {
		t.Fatalf("want one rule for the single rate-limited route, got %d", len(rules))
	}
	rule, _ := rules[0].(map[string]any)
	limit, _, _ := unstructured.NestedInt64(rule, "limit", "requests")
	if limit != 60 {
		t.Errorf("limit requests: got %d want 60", limit)
	}
	if unit, _, _ := unstructured.NestedString(rule, "limit", "unit"); unit != "Minute" {
		t.Errorf("limit unit: got %q want Minute — the CRD field is requests per minute", unit)
	}

	// The selector has to name the same header the route match names, or the
	// limit counts nothing. Both documents are built here from separate literals
	// and nothing in Go compares them, so compare the rendered output: a limit
	// that attaches to no request is invisible — routing still works, Envoy
	// accepts the policy, the CR reports Ready, and the tenant's declared cap
	// silently stops applying. Asserted against the route rule rather than
	// against the constant, so re-inlining the header on either side fails here.
	selectors, _, _ := unstructured.NestedSlice(rule, "clientSelectors")
	if len(selectors) != 1 {
		t.Fatalf("want one clientSelector, got %d", len(selectors))
	}
	sel, _ := selectors[0].(map[string]any)
	selHeaders, _, _ := unstructured.NestedSlice(sel, "headers")
	if len(selHeaders) != 1 {
		t.Fatalf("want one clientSelector header, got %d", len(selHeaders))
	}
	selHeader, _ := selHeaders[0].(map[string]any)
	selName, _ := selHeader["name"].(string)
	selValue, _ := selHeader["value"].(string)

	matchRule := ruleFor(t, renderedRouteRules(t, cl), "chat")
	matchHeaders, _, _ := unstructured.NestedSlice(matchRule, "matches")
	firstMatch, _ := matchHeaders[0].(map[string]any)
	mHeaders, _, _ := unstructured.NestedSlice(firstMatch, "headers")
	mHeader, _ := mHeaders[0].(map[string]any)
	matchName, _ := mHeader["name"].(string)

	if selName != matchName {
		t.Errorf("rate-limit selector header %q != route match header %q — the limit would match no request",
			selName, matchName)
	}
	if selValue != "chat" {
		t.Errorf("rate-limit selector value: got %q want the route name %q", selValue, "chat")
	}

	// Clearing the limit must retract the policy.
	cleared := twoRouteGateway()
	cleared.Spec.Routes[0].RateLimit = 0
	if _, err := r.reconcileSelf(ctx, cleared); err != nil {
		t.Fatalf("reconcileSelf (cleared): %v", err)
	}
	stale := &unstructured.Unstructured{}
	stale.SetGroupVersionKind(envoyGatewayGV.WithKind("BackendTrafficPolicy"))
	key := types.NamespacedName{Namespace: "tenants-" + ctrlTestPlatform, Name: ctrlTestPlatform + "-gateway-ratelimit"}
	if err := cl.Get(ctx, key, stale); err == nil {
		t.Error("clearing every rate limit must delete the policy, not leave it enforcing")
	}
}

// TestModelGatewayApplyStatus_GuardrailUnenforcedCondition covers the status
// surfacing: a non-empty unguarded list flips the GuardrailUnenforced condition
// True, an empty one keeps it False.
func TestModelGatewayApplyStatus_GuardrailUnenforcedCondition(t *testing.T) {
	s := mgwScheme(t)
	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ctrlTestNS},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: ctrlTestPlatform},
			Routes:      []agentsv1alpha1.ModelRouteSpec{{Name: "oss", ModelSource: agentsv1alpha1.ModelSourceImported, ModelID: "arn:x"}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(mg).WithStatusSubresource(mg).Build()
	r := &ModelGatewayReconciler{Client: cl, Scheme: s}

	find := func() *metav1.Condition {
		for i := range mg.Status.Conditions {
			if mg.Status.Conditions[i].Type == guardrailConditionType {
				return &mg.Status.Conditions[i]
			}
		}
		return nil
	}

	unguarded := []unguardedRoute{{route: "oss", gap: gapImportedModel}}
	if err := r.modelGatewayApplyStatus(context.Background(), mg, gatewayReconcileResult{phase: phaseReady, endpoint: "http://gw", unguarded: unguarded}); err != nil {
		t.Fatalf("applyStatus (unguarded): %v", err)
	}
	if c := find(); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("an unguarded route must set the condition True, got %v", c)
	}

	if err := r.modelGatewayApplyStatus(context.Background(), mg, gatewayReconcileResult{phase: phaseReady, endpoint: "http://gw"}); err != nil {
		t.Fatalf("applyStatus (clear): %v", err)
	}
	if c := find(); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("no unguarded route must set the condition False, got %v", c)
	}
}

// TestCleanupGatewayResources covers the finalizer path. The Gateway is what
// owns the Envoy Deployment, so an incomplete cleanup leaves a pod running and
// a Service answering for a tenant that no longer exists.
func TestCleanupGatewayResources(t *testing.T) {
	s := mgwScheme(t)
	ctx := context.Background()

	t.Run("removes everything it rendered", func(t *testing.T) {
		cl := readyPlatform(t, s)
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
		mg := twoRouteGateway()
		if _, err := r.reconcileSelf(ctx, mg); err != nil {
			t.Fatalf("reconcileSelf: %v", err)
		}
		if err := r.cleanupGatewayResources(ctx, mg); err != nil {
			t.Fatalf("cleanupGatewayResources: %v", err)
		}
		for _, res := range []struct {
			gv   schema.GroupVersion
			kind string
			name string
		}{
			{gatewayAPIGV, "Gateway", ctrlTestPlatform + "-gateway"},
			{envoyGatewayGV, "EnvoyProxy", ctrlTestPlatform + "-gateway"},
			{envoyGatewayGV, "ClientTrafficPolicy", ctrlTestPlatform + "-gateway-buffer"},
			{envoyGatewayGV, "Backend", ctrlTestPlatform + "-bedrock"},
			{gatewayAPIGV, "BackendTLSPolicy", ctrlTestPlatform + "-bedrock-tls"},
			{aiGatewayGV, "AIGatewayRoute", ctrlTestPlatform + "-gateway"},
			{aiGatewayGV, "AIServiceBackend", ctrlTestPlatform + "-chat"},
			{aiGatewayGV, "BackendSecurityPolicy", ctrlTestPlatform + "-chat"},
			{envoyGatewayGV, "BackendTrafficPolicy", ctrlTestPlatform + "-gateway-ratelimit"},
		} {
			o := &unstructured.Unstructured{}
			o.SetGroupVersionKind(res.gv.WithKind(res.kind))
			key := types.NamespacedName{Namespace: "tenants-" + ctrlTestPlatform, Name: res.name}
			if err := cl.Get(ctx, key, o); err == nil {
				t.Errorf("%s %s survived cleanup", res.kind, res.name)
			}
		}
	})

	t.Run("tolerates a platform already gone", func(t *testing.T) {
		// Deleting the Platform takes the tenant namespace with it, so there is
		// nothing left to reap and the finalizer must not wedge.
		cl := fake.NewClientBuilder().WithScheme(s).Build()
		r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
		if err := r.cleanupGatewayResources(ctx, twoRouteGateway()); err != nil {
			t.Fatalf("cleanup with no Platform must be a no-op: %v", err)
		}
	})
}

// ── helpers for reading back the rendered AIGatewayRoute ──────────

func renderedRouteRules(t *testing.T, cl client.Client) []any {
	t.Helper()
	route := getRendered(t, cl, aiGatewayGV, "AIGatewayRoute", ctrlTestPlatform+"-gateway")
	rules, found, err := unstructured.NestedSlice(route.Object, "spec", "rules")
	if err != nil || !found {
		t.Fatalf("AIGatewayRoute has no rules: found=%v err=%v", found, err)
	}
	return rules
}

// ruleFor returns the rule matching the given route name on the x-ai-eg-model
// header — the header Envoy AI Gateway derives from the request body.
func ruleFor(t *testing.T, rules []any, routeName string) map[string]any {
	t.Helper()
	for _, raw := range rules {
		rule, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		matches, _, _ := unstructured.NestedSlice(rule, "matches")
		for _, m := range matches {
			match, ok := m.(map[string]any)
			if !ok {
				continue
			}
			headers, _, _ := unstructured.NestedSlice(match, "headers")
			for _, h := range headers {
				header, ok := h.(map[string]any)
				if !ok {
					continue
				}
				if header["name"] == "x-ai-eg-model" && header["value"] == routeName {
					return rule
				}
			}
		}
	}
	t.Fatalf("no rule matches x-ai-eg-model=%q", routeName)
	return nil
}

func firstBackendRef(t *testing.T, rule map[string]any) map[string]any {
	t.Helper()
	refs, found, _ := unstructured.NestedSlice(rule, "backendRefs")
	if !found || len(refs) == 0 {
		t.Fatal("rule has no backendRefs")
	}
	ref, ok := refs[0].(map[string]any)
	if !ok {
		t.Fatal("backendRef is not an object")
	}
	return ref
}

func backendRefField(t *testing.T, rule map[string]any, field string) string {
	t.Helper()
	v, _ := firstBackendRef(t, rule)[field].(string)
	return v
}

// backendRefBody flattens the backendRef's bodyMutation into path→value.
func backendRefBody(t *testing.T, rule map[string]any) map[string]string {
	t.Helper()
	out := map[string]string{}
	set, found, _ := unstructured.NestedSlice(firstBackendRef(t, rule), "bodyMutation", "set")
	if !found {
		return out
	}
	for _, f := range set {
		field, ok := f.(map[string]any)
		if !ok {
			continue
		}
		path, _ := field["path"].(string)
		value, _ := field["value"].(string)
		out[path] = value
	}
	return out
}

// backendRefRemoved is the list of fields the backendRef's bodyMutation removes.
func backendRefRemoved(t *testing.T, rule map[string]any) []string {
	t.Helper()
	removed, _, _ := unstructured.NestedStringSlice(firstBackendRef(t, rule), "bodyMutation", "remove")
	return removed
}

// backendRefHeaders flattens the backendRef's headerMutation into name→value.
func backendRefHeaders(t *testing.T, rule map[string]any) map[string]string {
	t.Helper()
	out := map[string]string{}
	set, found, _ := unstructured.NestedSlice(firstBackendRef(t, rule), "headerMutation", "set")
	if !found {
		return out
	}
	for _, h := range set {
		header, ok := h.(map[string]any)
		if !ok {
			continue
		}
		name, _ := header["name"].(string)
		value, _ := header["value"].(string)
		out[name] = value
	}
	return out
}
