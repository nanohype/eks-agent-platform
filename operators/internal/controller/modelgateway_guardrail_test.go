/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
)

// TestResolveGuardrail pins the precedence a route's guardrail resolves by, and
// that only a numbered version is ever applied.
func TestResolveGuardrail(t *testing.T) {
	baseline := guardrail{id: "baseline", version: "3"}
	routeRef := &agentsv1alpha1.GuardrailRef{Name: "routegr", Version: 7}
	gatewayRef := &agentsv1alpha1.GuardrailRef{
		Name:    "arn:aws:bedrock:us-west-2:123456789012:guardrail/gatewaygr",
		Version: 12,
	}

	cases := []struct {
		name       string
		gatewayRef *agentsv1alpha1.GuardrailRef
		routeRef   *agentsv1alpha1.GuardrailRef
		baseline   guardrail
		want       guardrail
		wantGap    guardrailGap
	}{
		{"the route's own ref wins", gatewayRef, routeRef, baseline, guardrail{id: "routegr", version: "7"}, gapNone},
		{"then the gateway default", gatewayRef, nil, baseline, guardrail{id: gatewayRef.Name, version: "12"}, gapNone},
		{"then the cluster baseline", nil, nil, baseline, baseline, gapNone},
		{"nothing resolves without any of the three", nil, nil, guardrail{}, guardrail{}, gapNoGuardrail},
		// The draft changes every time the guardrail is edited. A baseline is
		// read from SSM rather than from a validated ref, so it is held to the
		// same rule as a ref.
		{"a baseline published as its draft is not applied", nil, nil, guardrail{id: "baseline", version: "DRAFT"}, guardrail{}, gapUnversioned},
		{"a baseline without its version is not applied", nil, nil, guardrail{id: "baseline"}, guardrail{}, gapUnversioned},
		// A ModelGateway stored before the CRD required a version decodes with
		// version 0. The route named a guardrail, so it is reported rather than
		// handed the gateway default in its place.
		{"a ref stored without a version is not applied, and nothing stands in", gatewayRef, &agentsv1alpha1.GuardrailRef{Name: "routegr"}, baseline, guardrail{}, gapUnversioned},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mg := &agentsv1alpha1.ModelGateway{Spec: agentsv1alpha1.ModelGatewaySpec{DefaultGuardrailRef: tc.gatewayRef}}
			route := agentsv1alpha1.ModelRouteSpec{Name: "r", ModelFamily: "anthropic", ModelID: "m", GuardrailRef: tc.routeRef}
			got, gap := resolveGuardrail(mg, route, tc.baseline)
			if got != tc.want || gap != tc.wantGap {
				t.Errorf("resolveGuardrail = (%+v, %v), want (%+v, %v)", got, gap, tc.want, tc.wantGap)
			}
		})
	}
}

// TestModelGatewayDraftBaselineIsNotApplied: a cluster baseline published as
// its draft is not applied to any route. The routes carry no guardrail headers
// and are named on the condition, rather than counted as guarded.
func TestModelGatewayDraftBaselineIsNotApplied(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: "baseline-gr", GuardrailVersion: "DRAFT"}
	mg := twoRouteGateway()

	res, err := r.reconcileSelf(context.Background(), mg)
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	want := []unguardedRoute{{route: "chat", gap: gapUnversioned}, {route: "cheap", gap: gapUnversioned}}
	if !reflect.DeepEqual(res.unguarded, want) {
		t.Fatalf("unguarded routes: got %v want %v", res.unguarded, want)
	}
	rules := renderedRouteRules(t, cl)
	for _, route := range []string{"chat", "cheap"} {
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); len(got) != 0 {
			t.Errorf("route %s must not carry the draft, got guardrail headers %v", route, got)
		}
	}
	cond := guardrailCondition(mg, res.routesRendered(), res.unguarded)
	if cond.Status != metav1.ConditionTrue || !strings.HasPrefix(cond.Message, "served without a guardrail on every call: chat, cheap (its guardrail names no numbered version") {
		t.Errorf("condition: got %s %q", cond.Status, cond.Message)
	}
}

// TestModelGatewayGuardrailGaps renders one route of every kind and checks what
// each carries upstream and how the GuardrailUnenforced condition names it.
//
// An anthropic-family route is all InvokeModel, so it carries the guardrail as
// headers. A chat route on any other family goes through Converse, so it
// carries it in the request body. An embeddings route carries none, because
// Bedrock refuses a call naming a guardrail on an embedding model, and neither
// does an embedding model left at task chat, an imported route or a route
// nothing resolves a guardrail for. Those four are reported.
func TestModelGatewayGuardrailGaps(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}

	routeRef := &agentsv1alpha1.GuardrailRef{Name: "routegr", Version: 7}
	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ctrlTestNS},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: ctrlTestPlatform},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "claude", ModelFamily: "anthropic", ModelID: "anthropic.claude-sonnet-4-6-v1:0", GuardrailRef: routeRef},
				{Name: "nova", ModelFamily: "amazon-nova", ModelID: "amazon.nova-pro-v1:0", GuardrailRef: routeRef},
				{Name: "embed", ModelFamily: "amazon-titan", ModelID: "amazon.titan-embed-text-v2:0", Task: agentsv1alpha1.RouteTaskEmbeddings, GuardrailRef: routeRef},
				// The same kind of model, left at the default task.
				{Name: "titan", ModelFamily: "amazon-titan", ModelID: "amazon.titan-embed-text-v2:0", GuardrailRef: routeRef},
				{Name: "oss", ModelSource: agentsv1alpha1.ModelSourceImported, ModelID: "arn:aws:bedrock:us-west-2:123456789012:imported-model/abc123", GuardrailRef: routeRef},
				// No ref, no gateway default and no baseline on this reconciler.
				{Name: "bare", ModelFamily: "anthropic", ModelID: "anthropic.claude-haiku-4-5-v1:0"},
			},
		},
	}

	res, err := r.reconcileSelf(context.Background(), mg)
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}

	want := []unguardedRoute{
		{route: "embed", gap: gapEmbeddings},
		{route: "titan", gap: gapEmbeddingModelAsChat},
		{route: "oss", gap: gapImportedModel},
		{route: "bare", gap: gapNoGuardrail},
	}
	if !reflect.DeepEqual(res.unguarded, want) {
		t.Fatalf("unguarded routes: got %v want %v", res.unguarded, want)
	}

	rules := renderedRouteRules(t, cl)
	claude := ruleFor(t, rules, "claude")
	if got, want := backendRefHeaders(t, claude), map[string]string{guardrailIDHeader: "routegr", guardrailVersionHeader: "7"}; !reflect.DeepEqual(got, want) {
		t.Errorf("claude guardrail headers: got %v want %v, the ref's numbered version", got, want)
	}
	if got := backendRefBody(t, claude); len(got) != 0 {
		t.Errorf("an InvokeModel route takes its guardrail in the headers, so its body mutation sets nothing, got %v", got)
	}
	// The caller's amazon-bedrock-guardrailConfig would decide which input the
	// guardrail evaluates; left in the body, it narrows the guardrail to
	// whatever the caller tags. The name is Bedrock's, so it is spelled out
	// here rather than read back from the constant under test.
	if got, want := backendRefRemoved(t, claude), []string{"amazon-bedrock-guardrailConfig"}; !reflect.DeepEqual(got, want) {
		t.Errorf("claude body removals: got %v want %v", got, want)
	}
	nova := ruleFor(t, rules, "nova")
	if got, want := backendRefBody(t, nova), map[string]string{converseGuardrailField: `{"guardrailIdentifier":"routegr","guardrailVersion":"7"}`}; !reflect.DeepEqual(got, want) {
		t.Errorf("nova guardrailConfig: got %v want %v, the ref's numbered version in the Converse body", got, want)
	}
	if got := backendRefHeaders(t, nova); len(got) != 0 {
		t.Errorf("Converse does not read the guardrail headers, so a Converse route must not carry them, got %v", got)
	}
	if got := backendRefRemoved(t, nova); len(got) != 0 {
		t.Errorf("a Converse body defines no amazon-bedrock-guardrailConfig, so a Converse route removes nothing, got %v", got)
	}
	for _, route := range []string{"embed", "titan", "oss", "bare"} {
		rule := ruleFor(t, rules, route)
		if h, b, rm := backendRefHeaders(t, rule), backendRefBody(t, rule), backendRefRemoved(t, rule); len(h) != 0 || len(b) != 0 || len(rm) != 0 {
			t.Errorf("route %s carries no guardrail, so it must carry no guardrail headers or body mutation, got %v, %v and %v", route, h, b, rm)
		}
	}

	cond := guardrailCondition(mg, res.routesRendered(), res.unguarded)
	if cond.Type != guardrailConditionType || cond.Status != metav1.ConditionTrue || cond.Reason != "RoutesUnguarded" {
		t.Fatalf("condition: got %s=%s/%s want %s=True/RoutesUnguarded", cond.Type, cond.Status, cond.Reason, guardrailConditionType)
	}
	// One clause per gap, in a fixed order, so the message reads the same on
	// every pass and names each route beside why it is unguarded.
	clauses := strings.Split(strings.TrimPrefix(cond.Message, "served without a guardrail on every call: "), "; ")
	wantPrefixes := []string{"oss (an imported model", "embed (an embedding model:", "titan (an embedding model left at task chat", "bare (no guardrail resolved"}
	if len(clauses) != len(wantPrefixes) {
		t.Fatalf("message %q: got %d clauses want %d", cond.Message, len(clauses), len(wantPrefixes))
	}
	for i, prefix := range wantPrefixes {
		if !strings.HasPrefix(clauses[i], prefix) {
			t.Errorf("clause %d: got %q want it to start %q", i, clauses[i], prefix)
		}
	}
}

// TestModelGatewayConverseGuardrailIsJSON: Envoy AI Gateway reads a body
// mutation's value as JSON and writes it into the translated Converse request,
// so the value must decode to Bedrock's guardrailConfig, whatever the
// identifier holds. The cluster baseline is read from SSM rather than from a
// validated ref, and a guardrail ARN carries colons and a slash.
func TestModelGatewayConverseGuardrailIsJSON(t *testing.T) {
	const arn = "arn:aws:bedrock:us-west-2:123456789012:guardrail/abc123"
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: arn, GuardrailVersion: "3"}
	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ctrlTestNS},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: ctrlTestPlatform},
			// Task unset reads as chat, the value the CRD defaults it to.
			Routes: []agentsv1alpha1.ModelRouteSpec{{Name: "llama", ModelFamily: "meta", ModelID: "meta.llama3-3-70b-instruct-v1:0"}},
		},
	}
	res, err := r.reconcileSelf(context.Background(), mg)
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	if len(res.unguarded) != 0 {
		t.Fatalf("a chat route carrying the baseline in its Converse body is guarded, got unguarded %v", res.unguarded)
	}
	value := backendRefBody(t, ruleFor(t, renderedRouteRules(t, cl), "llama"))[converseGuardrailField]
	var got map[string]any
	if err := json.Unmarshal([]byte(value), &got); err != nil {
		t.Fatalf("guardrailConfig %q is not JSON: %v", value, err)
	}
	if want := map[string]any{"guardrailIdentifier": arn, "guardrailVersion": "3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("guardrailConfig: got %v want %v", got, want)
	}
}

// TestModelGatewayEmbeddingsRouteCarriesNoGuardrail: a guardrail that resolves
// for an embeddings route, here the cluster baseline, is not applied, because
// Bedrock refuses a call naming one on an embedding model. The route is
// reported instead.
func TestModelGatewayEmbeddingsRouteCarriesNoGuardrail(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2", GuardrailID: "baseline-gr", GuardrailVersion: "1"}
	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: ctrlTestNS},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: ctrlTestPlatform},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "embed", ModelFamily: "amazon-titan", ModelID: "amazon.titan-embed-text-v2:0", Task: agentsv1alpha1.RouteTaskEmbeddings},
			},
		},
	}
	res, err := r.reconcileSelf(context.Background(), mg)
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	if want := []unguardedRoute{{route: "embed", gap: gapEmbeddings}}; !reflect.DeepEqual(res.unguarded, want) {
		t.Fatalf("unguarded routes: got %v want %v", res.unguarded, want)
	}
	rule := ruleFor(t, renderedRouteRules(t, cl), "embed")
	if h, b := backendRefHeaders(t, rule), backendRefBody(t, rule); len(h) != 0 || len(b) != 0 {
		t.Errorf("an embeddings route must carry no guardrail, got headers %v and body %v", h, b)
	}
}

// TestModelGatewayGuardedRoutesReportNone: a gateway whose every route is an
// anthropic-family foundation route carrying a guardrail is reported False.
func TestModelGatewayGuardedRoutesReportNone(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	r := &ModelGatewayReconciler{Client: cl, Scheme: s, Region: "us-west-2"}
	mg := twoRouteGateway()
	mg.Spec.DefaultGuardrailRef = &agentsv1alpha1.GuardrailRef{Name: "gatewaygr", Version: 1}

	res, err := r.reconcileSelf(context.Background(), mg)
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	if len(res.unguarded) != 0 {
		t.Fatalf("every route carries the gateway default, got unguarded %v", res.unguarded)
	}
	cond := guardrailCondition(mg, res.routesRendered(), res.unguarded)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "AllRoutesGuarded" {
		t.Errorf("condition: got %s/%s want False/AllRoutesGuarded", cond.Status, cond.Reason)
	}
}

// TestIsEmbeddingModel: the embedding models of the families a route can name,
// by foundation-model id or inference-profile id, and none of their chat or
// text siblings.
func TestIsEmbeddingModel(t *testing.T) {
	for _, tc := range []struct {
		route agentsv1alpha1.ModelRouteSpec
		want  bool
	}{
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.titan-embed-text-v2:0"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.titan-embed-image-v1"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.titan-embed-g1-text-02"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.nova-2-multimodal-embeddings-v1:0"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "cohere.embed-english-v3"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "cohere.embed-v4:0"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "us.cohere.embed-v4:0"}, true},
		// The model called is the inference profile's when the route sets one.
		{agentsv1alpha1.ModelRouteSpec{ModelID: "cohere.embed-v4:0", CrossRegionProfile: "global.cohere.embed-v4:0"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "anthropic.claude-sonnet-4-6-v1:0", CrossRegionProfile: "us.cohere.embed-v4:0"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.titan-embed-text-v2:0", CrossRegionProfile: "us.anthropic.claude-sonnet-4-6"}, false},
		// A profile ARN may name an application inference profile, whose ARN
		// names no model, so the route's modelId stands for the model then.
		{agentsv1alpha1.ModelRouteSpec{ModelID: "cohere.embed-v4:0", CrossRegionProfile: "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/a1b2c3d4e5f6"}, true},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "anthropic.claude-sonnet-4-6-v1:0", CrossRegionProfile: "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/a1b2c3d4e5f6"}, false},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.titan-text-premier-v1:0"}, false},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.nova-pro-v1:0"}, false},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "amazon.nova-pro-v1:0", CrossRegionProfile: "us.amazon.nova-pro-v1:0"}, false},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "cohere.command-r-plus-v1:0"}, false},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "cohere.rerank-v3-5:0"}, false},
		{agentsv1alpha1.ModelRouteSpec{ModelID: "anthropic.claude-sonnet-4-6-v1:0"}, false},
	} {
		if got := isEmbeddingModel(tc.route); got != tc.want {
			t.Errorf("isEmbeddingModel(%s, profile %q) = %v, want %v", tc.route.ModelID, tc.route.CrossRegionProfile, got, tc.want)
		}
	}
}
