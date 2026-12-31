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

// TestSandboxPool_PlatformRefIsImmutable: a pool belongs to one Platform for its lifetime.
func TestSandboxPool_PlatformRefIsImmutable(t *testing.T) {
	secret := corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "first"}, Key: "first", Optional: ptr.To(false),
	}
	platformRefIsImmutable(t, "pool", &agentsv1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "pool"), Namespace: testNs},
		Spec: agentsv1alpha1.SandboxPoolSpec{
			PlatformRef:          commonv1alpha1.LocalRef{Name: "first"},
			EnvironmentID:        "env_test",
			EnvironmentKeySecret: secret,
			APIKeySecret:         &secret,
			Image:                "example.com/worker:1",
			RuntimeClassName:     ptr.To("runc"),
		},
	}, `{"spec":{
		"environmentId":"env_other","environmentKeySecret":{"name":"other","key":"other","optional":true},
		"apiKeySecret":{"name":"other","key":"other","optional":true},"image":"example.com/worker:2",
		"scaling":{"minReplicas":2,"maxReplicas":3,"queueDepthTarget":4},
		"resources":{"limits":{"cpu":"1"}},"runtimeClassName":"gvisor"}}`, reconcileSandboxPool)
}
