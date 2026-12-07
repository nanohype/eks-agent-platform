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
