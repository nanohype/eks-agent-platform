/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
)

// TestAgentSandbox_PlatformRefIsImmutable: a sandbox belongs to one Platform for its
// lifetime.
func TestAgentSandbox_PlatformRefIsImmutable(t *testing.T) {
	platformRefIsImmutable(t, "sandbox", &agentsv1alpha1.AgentSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "box"), Namespace: testNs},
		Spec: agentsv1alpha1.AgentSandboxSpec{
			PlatformRef:      commonv1alpha1.LocalRef{Name: "first"},
			Image:            "ghcr.io/nanohype/fab:test",
			Command:          []string{"first"},
			Args:             []string{"first"},
			Env:              []corev1.EnvVar{{Name: "FIRST", Value: "first"}},
			RuntimeClassName: ptr.To("runc"),
			WritablePaths:    []string{"/first"},
		},
	}, `{"spec":{
		"image":"example.com/session:2","command":["other"],"args":["other"],
		"env":[{"name":"OTHER","value":"other"}],"runtimeClassName":"gvisor",
		"resources":{"limits":{"cpu":"1"}},"ttlSecondsAfterFinished":1,
		"writablePaths":["/other"],"activeDeadlineSeconds":1}}`, reconcileAgentSandbox)
}
