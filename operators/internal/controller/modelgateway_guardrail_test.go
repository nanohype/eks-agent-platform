/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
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
		// The draft changes every time the guardrail is edited. A baseline
		// published as its draft is the one this cluster's bedrock component
		// carried, so it is held to the same rule as a ref.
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
// The headers reach InvokeModel only. An anthropic-family route is all
// InvokeModel, so it is guarded. A route on any other family carries the
// headers for its InvokeModel calls (embeddings) while its chat calls go
// through Converse, which does not read them, so it is reported. An imported
// route carries nothing, and a route nothing resolves a guardrail for carries
// nothing either; both are reported.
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
		{route: "nova", gap: gapConverse},
		{route: "oss", gap: gapImportedModel},
		{route: "bare", gap: gapNoGuardrail},
	}
	if !reflect.DeepEqual(res.unguarded, want) {
		t.Fatalf("unguarded routes: got %v want %v", res.unguarded, want)
	}

	rules := renderedRouteRules(t, cl)
	guarded := map[string]string{guardrailIDHeader: "routegr", guardrailVersionHeader: "7"}
	for _, route := range []string{"claude", "nova"} {
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); !reflect.DeepEqual(got, guarded) {
			t.Errorf("route %s guardrail headers: got %v want %v, the ref's numbered version", route, got, guarded)
		}
	}
	for _, route := range []string{"oss", "bare"} {
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); len(got) != 0 {
			t.Errorf("route %s carries no guardrail, so it must carry no guardrail headers, got %v", route, got)
		}
	}

	cond := guardrailCondition(mg, res.routesRendered(), res.unguarded)
	if cond.Type != guardrailConditionType || cond.Status != metav1.ConditionTrue || cond.Reason != "RoutesUnguarded" {
		t.Fatalf("condition: got %s=%s/%s want %s=True/RoutesUnguarded", cond.Type, cond.Status, cond.Reason, guardrailConditionType)
	}
	// One clause per gap, in a fixed order, so the message reads the same on
	// every pass and names each route beside why it is unguarded.
	clauses := strings.Split(strings.TrimPrefix(cond.Message, "served without a guardrail on every call: "), "; ")
	wantPrefixes := []string{"oss (an imported model", "bare (no guardrail resolved", "nova (chat calls go through Converse"}
	if len(clauses) != len(wantPrefixes) {
		t.Fatalf("message %q: got %d clauses want %d", cond.Message, len(clauses), len(wantPrefixes))
	}
	for i, prefix := range wantPrefixes {
		if !strings.HasPrefix(clauses[i], prefix) {
			t.Errorf("clause %d: got %q want it to start %q", i, clauses[i], prefix)
		}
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
