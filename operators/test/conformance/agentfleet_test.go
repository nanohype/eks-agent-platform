/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
)

func ptrI32(v int32) *int32 { return &v }

func TestAgentFleet_CreateGetDelete(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	af := &agentsv1alpha1.AgentFleet{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "f"), Namespace: testNs},
		Spec: agentsv1alpha1.AgentFleetSpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "conformance-platform"},
			Agents: []agentsv1alpha1.AgentSpec{
				{Name: "assistant", SystemPrompt: "you help", ModelRoute: "primary", Image: "ghcr.io/acme/agent:v1"},
			},
		},
	}

	mustCreate(ctx, t, af)

	var got agentsv1alpha1.AgentFleet
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: af.Name, Namespace: testNs}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	// Scaling defaults applied by CRD.
	if got.Spec.Scaling.Min == nil || *got.Spec.Scaling.Min != 1 {
		t.Errorf("scaling.min default: got %v want 1", got.Spec.Scaling.Min)
	}
	if got.Spec.Scaling.Max == nil || *got.Spec.Scaling.Max != 10 {
		t.Errorf("scaling.max default: got %v want 10", got.Spec.Scaling.Max)
	}
}

// Kill-switch invariant: min=0 must be representable for scale-to-zero.
func TestAgentFleet_ScalingMinZeroRoundTrips(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	af := &agentsv1alpha1.AgentFleet{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "f"), Namespace: testNs},
		Spec: agentsv1alpha1.AgentFleetSpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "conformance-platform"},
			Scaling:     agentsv1alpha1.ScalingSpec{Enabled: false, Min: ptrI32(0), Max: ptrI32(1)},
			Agents: []agentsv1alpha1.AgentSpec{
				{Name: "assistant", SystemPrompt: "you help", ModelRoute: "primary", Image: "ghcr.io/acme/agent:v1"},
			},
		},
	}

	mustCreate(ctx, t, af)

	var got agentsv1alpha1.AgentFleet
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: af.Name, Namespace: testNs}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Scaling.Min == nil || *got.Spec.Scaling.Min != 0 {
		t.Errorf("scaling.min: got %v want 0 (kill-switch must be representable)", got.Spec.Scaling.Min)
	}
}

// TestAgentFleet_PlatformRefIsImmutable: a fleet belongs to one Platform for its lifetime.
func TestAgentFleet_PlatformRefIsImmutable(t *testing.T) {
	platformRefIsImmutable(t, "fleet", &agentsv1alpha1.AgentFleet{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "f"), Namespace: testNs},
		Spec: agentsv1alpha1.AgentFleetSpec{
			PlatformRef: commonv1alpha1.LocalRef{Name: "first"},
			Agents: []agentsv1alpha1.AgentSpec{
				{Name: "assistant", SystemPrompt: "you help", ModelRoute: "primary", Image: "ghcr.io/acme/agent:v1"},
			},
			Scaling: agentsv1alpha1.ScalingSpec{
				Enabled: true, Min: ptr.To[int32](1), Max: ptr.To[int32](2), QueueDepthTrigger: 3,
				QueueURL: "https://sqs.us-west-2.amazonaws.com/123456789012/first",
			},
		},
	}, `{"spec":{
		"agents":[{"name":"other","systemPrompt":"other","modelRoute":"other","image":"example.com/agent:2",
			"replicas":2,"resources":{"limits":{"cpu":"1"}}}],
		"scaling":{"enabled":false,"min":2,"max":3,"queueDepthTrigger":4,
			"queueUrl":"https://sqs.us-west-2.amazonaws.com/123456789012/other"}}}`, reconcileFleet)
}
