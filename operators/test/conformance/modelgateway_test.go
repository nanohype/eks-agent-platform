/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
)

func TestModelGateway_CreateGetDelete(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "g"), Namespace: testNs},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "conformance-platform"},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{
					Name:        "primary",
					ModelFamily: "anthropic",
					ModelID:     "us.anthropic.claude-3-5-sonnet-20241022-v2:0",
					RateLimit:   60,
				},
			},
		},
	}

	mustCreate(ctx, t, mg)

	var got agentsv1alpha1.ModelGateway
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: mg.Name, Namespace: testNs}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Spec.Routes) != 1 || got.Spec.Routes[0].ModelID != "us.anthropic.claude-3-5-sonnet-20241022-v2:0" {
		t.Errorf("spec.routes round-trip: got %#v", got.Spec.Routes)
	}
}

func TestModelGateway_RejectsEmptyRoutes(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "g"), Namespace: testNs},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "conformance-platform"},
			Routes:      []agentsv1alpha1.ModelRouteSpec{}, // empty — should violate MinItems=1
		},
	}

	err := k8sClient.Create(ctx, mg)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, mg) })
		t.Fatalf("expected validation error for empty routes, got nil")
	}
}

func TestModelGateway_RejectsInvalidModelFamily(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "g"), Namespace: testNs},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "conformance-platform"},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "x", ModelFamily: "not-a-family", ModelID: "x"},
			},
		},
	}

	err := k8sClient.Create(ctx, mg)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, mg) })
		t.Fatalf("expected validation error for invalid modelFamily, got nil")
	}
}

// guardrailGateway is a one-route gateway whose route names the given guardrail.
func guardrailGateway(t *testing.T, ref *agentsv1alpha1.GuardrailRef) *agentsv1alpha1.ModelGateway {
	return &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "g"), Namespace: testNs},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "conformance-platform"},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "primary", ModelFamily: "anthropic", ModelID: "anthropic.claude-sonnet-4-6-v1:0", GuardrailRef: ref},
			},
		},
	}
}

// TestModelGateway_GuardrailRefNamesANumberedVersion: a ref names a guardrail by
// id or ARN together with a numbered version, and both survive the round trip.
func TestModelGateway_GuardrailRefNamesANumberedVersion(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	for form, name := range map[string]string{
		"by id":  "abc123",
		"by ARN": "arn:aws:bedrock:us-west-2:123456789012:guardrail/abc123",
	} {
		t.Run(form, func(t *testing.T) {
			mg := guardrailGateway(t, &agentsv1alpha1.GuardrailRef{Name: name, Version: 3})
			mustCreate(ctx, t, mg)

			var got agentsv1alpha1.ModelGateway
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: mg.Name, Namespace: testNs}, &got); err != nil {
				t.Fatalf("get: %v", err)
			}
			if ref := got.Spec.Routes[0].GuardrailRef; ref == nil || ref.Name != name || ref.Version != 3 {
				t.Errorf("guardrailRef round-trip: got %+v", ref)
			}
		})
	}
}

// TestModelGateway_GuardrailRefRefusesTheDraft: the working draft changes every
// time the guardrail is edited, so the API server refuses a ref that names it,
// a ref with no version, and an identifier Bedrock would not accept.
func TestModelGateway_GuardrailRefRefusesTheDraft(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	ref := func(name string, version any) map[string]any {
		r := map[string]any{"name": name}
		if version != nil {
			r["version"] = version
		}
		return r
	}
	cases := []struct {
		name string
		ref  map[string]any
	}{
		{"the draft by name", ref("abc123", "DRAFT")},
		{"no version", ref("abc123", nil)},
		{"version zero", ref("abc123", int64(0))},
		{"an identifier Bedrock would refuse", ref("Not_A_Guardrail", int64(1))},
		{"an ARN for something other than a guardrail", ref("arn:aws:bedrock:us-west-2:123456789012:imported-model/abc123", int64(1))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": agentsv1alpha1.GroupVersion.String(),
				"kind":       "ModelGateway",
				"metadata":   map[string]any{"name": uniqueName(t, "g"), "namespace": testNs},
				"spec": map[string]any{
					"platformRef": map[string]any{"name": "conformance-platform"},
					"routes": []any{map[string]any{
						"name": "primary", "modelFamily": "anthropic",
						"modelId": "anthropic.claude-sonnet-4-6-v1:0", "guardrailRef": tc.ref,
					}},
				},
			}}
			err := k8sClient.Create(ctx, u)
			if err == nil {
				t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })
				t.Fatalf("guardrailRef %v was admitted", tc.ref)
			}
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "guardrailRef") {
				t.Errorf("guardrailRef %v: want a validation error naming guardrailRef, got %v", tc.ref, err)
			}
		})
	}
}

// TestModelGateway_RouteTaskDefaultsToChat: a route that omits task is a chat
// route, which is where the gateway puts a guardrail, and an embeddings route
// keeps the task it declares.
func TestModelGateway_RouteTaskDefaultsToChat(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	mg := &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "g"), Namespace: testNs},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "conformance-platform"},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "chat", ModelFamily: "amazon-nova", ModelID: "amazon.nova-pro-v1:0"},
				{Name: "embed", ModelFamily: "amazon-titan", ModelID: "amazon.titan-embed-text-v2:0", Task: agentsv1alpha1.RouteTaskEmbeddings},
			},
		},
	}
	mustCreate(ctx, t, mg)

	var got agentsv1alpha1.ModelGateway
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: mg.Name, Namespace: testNs}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if task := got.Spec.Routes[0].Task; task != agentsv1alpha1.RouteTaskChat {
		t.Errorf("a route without a task: got %q want chat", task)
	}
	if task := got.Spec.Routes[1].Task; task != agentsv1alpha1.RouteTaskEmbeddings {
		t.Errorf("an embeddings route: got %q want embeddings", task)
	}
}

// TestModelGateway_RouteTaskRefusals: the API server refuses a task outside the
// two there are, and embeddings on an anthropic-family route, whose models are
// chat models: declared embeddings, it would carry no guardrail.
func TestModelGateway_RouteTaskRefusals(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	cases := []struct {
		name   string
		route  map[string]any
		naming string
	}{
		{"a task that does not exist", map[string]any{
			"name": "primary", "modelFamily": "amazon-nova", "modelId": "amazon.nova-pro-v1:0", "task": "completions",
		}, "spec.routes[0].task: Unsupported value"},
		{"embeddings on an anthropic-family route", map[string]any{
			"name": "primary", "modelFamily": "anthropic", "modelId": "anthropic.claude-sonnet-4-6-v1:0", "task": "embeddings",
		}, "task embeddings is not available on an anthropic-family route"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": agentsv1alpha1.GroupVersion.String(),
				"kind":       "ModelGateway",
				"metadata":   map[string]any{"name": uniqueName(t, "g"), "namespace": testNs},
				"spec": map[string]any{
					"platformRef": map[string]any{"name": "conformance-platform"},
					"routes":      []any{tc.route},
				},
			}}
			err := k8sClient.Create(ctx, u)
			if err == nil {
				t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })
				t.Fatalf("route %v was admitted", tc.route)
			}
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.naming) {
				t.Errorf("route %v: want a validation error naming %q, got %v", tc.route, tc.naming, err)
			}
		})
	}
}

// TestModelGateway_PlatformRefIsImmutable: a gateway belongs to one Platform for its
// lifetime.
func TestModelGateway_PlatformRefIsImmutable(t *testing.T) {
	platformRefIsImmutable(t, "gateway", &agentsv1alpha1.ModelGateway{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "g"), Namespace: testNs},
		Spec: agentsv1alpha1.ModelGatewaySpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "first"},
			Routes: []agentsv1alpha1.ModelRouteSpec{
				{Name: "primary", ModelFamily: "anthropic", ModelID: "anthropic.claude-sonnet-5"},
			},
			DefaultGuardrailRef: &agentsv1alpha1.GuardrailRef{Name: "first", Version: 1},
		},
	}, `{"spec":{
		"routes":[{"name":"other","modelFamily":"cohere","modelId":"cohere.embed-v4:0","task":"embeddings",
			"api":"OpenAI","rateLimit":5,"crossRegionProfile":"us","guardrailRef":{"name":"other","version":2}}],
		"defaultGuardrailRef":{"name":"other","version":2}}}`, reconcileGateway)
}
