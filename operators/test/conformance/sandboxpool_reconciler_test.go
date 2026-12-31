/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
)

func newSandboxPoolReconciler() *controller.SandboxPoolReconciler {
	return &controller.SandboxPoolReconciler{
		Client:      k8sClient,
		Scheme:      scheme,
		Concurrency: 1,
		ShimImage:   "ghcr.io/nanohype/eks-agent-platform/operator:test",
	}
}

func reconcileSandboxPool(ctx context.Context, t *testing.T, pool *agentsv1alpha1.SandboxPool) {
	t.Helper()
	r := newSandboxPoolReconciler()
	// First call adds the finalizer + 100ms requeue; subsequent calls
	// drive the real reconcile.
	for i := 0; i < 3; i++ {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: pool.Name, Namespace: pool.Namespace}})
		if err != nil {
			t.Fatalf("sandboxpool reconcile attempt %d: %v", i+1, err)
		}
		if res.RequeueAfter == 0 {
			return
		}
	}
}

func sandboxEnvKeyRef() corev1.SecretKeySelector {
	return corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "sandbox-env"},
		Key:                  "environment-key",
	}
}

// readySandboxPlatform creates a Platform, forces it Ready, and stubs the
// tenant namespace the PlatformReconciler would normally create — the
// shared fixture for SandboxPool tests that need a Ready Platform.
func readySandboxPlatform(ctx context.Context, t *testing.T) *platformv1alpha1.Platform {
	t.Helper()
	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "platfo"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "ops", Tenant: "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	p.Status.Phase = phaseReady
	p.Status.Namespace = controller.PlatformNamespace(p)
	if err := k8sClient.Status().Update(ctx, p); err != nil {
		t.Fatalf("force platform Ready: %v", err)
	}
	tenantNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: p.Status.Namespace}}
	if err := k8sClient.Create(ctx, tenantNs); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create tenant ns: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, tenantNs) })
	return p
}

func TestSandboxPoolReconciler_PendingWhenPlatformMissing(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	pool := &agentsv1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "pool"), Namespace: testNs},
		Spec: agentsv1alpha1.SandboxPoolSpec{
			PlatformRef:          commonv1alpha1.LocalRef{Name: "no-such-platform"},
			EnvironmentID:        "env_test",
			EnvironmentKeySecret: sandboxEnvKeyRef(),
		},
	}
	mustCreate(ctx, t, pool)
	reconcileSandboxPool(ctx, t, pool)

	var got agentsv1alpha1.SandboxPool
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: pool.Name, Namespace: pool.Namespace}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Phase != phasePending {
		t.Errorf("status.phase: got %q want phasePending (PlatformRef dangles)", got.Status.Phase)
	}
}

func TestSandboxPoolReconciler_ReadyWhenPlatformReady(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	p := readySandboxPlatform(ctx, t)

	runtimeClass := "gvisor"
	pool := &agentsv1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "pool"), Namespace: testNs},
		Spec: agentsv1alpha1.SandboxPoolSpec{
			PlatformRef:          commonv1alpha1.LocalRef{Name: p.Name},
			EnvironmentID:        "env_test",
			EnvironmentKeySecret: sandboxEnvKeyRef(),
			RuntimeClassName:     &runtimeClass,
		},
	}
	mustCreate(ctx, t, pool)
	reconcileSandboxPool(ctx, t, pool)

	var got agentsv1alpha1.SandboxPool
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: pool.Name, Namespace: pool.Namespace}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.Phase != phaseReady {
		t.Errorf("status.phase: got %q want phaseReady", got.Status.Phase)
	}
	// The worker Deployment must have landed in the tenant namespace.
	var dep appsv1.Deployment
	depKey := types.NamespacedName{Namespace: p.Status.Namespace, Name: "sandbox-" + pool.Name}
	if err := k8sClient.Get(ctx, depKey, &dep); err != nil {
		t.Fatalf("worker Deployment not created: %v", err)
	}
	// The runtimeClassName hardening dial must reach the worker pod spec.
	if rc := dep.Spec.Template.Spec.RuntimeClassName; rc == nil || *rc != runtimeClass {
		t.Errorf("worker RuntimeClassName: got %v want %q", rc, runtimeClass)
	}
	// The platform-tenant-contract OTel resource attributes must land on the
	// operator-created worker fleet pod, sourced from the owning Platform: the
	// operator honors on its own pods the same contract it enforces on tenants.
	assertOTelResourceAttrs(t, dep.Spec.Template.Spec.Containers, "worker", map[string]string{
		"agents.tenant":       "acme",
		"agents.platform":     p.Name,
		"agents.model_family": "anthropic", // Platform pins a single family
	})
}

// assertOTelResourceAttrs fails unless the named container carries an
// OTEL_RESOURCE_ATTRIBUTES env var whose comma-list contains every expected
// key=value pair. Shared by the SandboxPool worker and AgentSandbox session
// pod checks — the two pod specs the operator builds directly.
func assertOTelResourceAttrs(t *testing.T, containers []corev1.Container, name string, want map[string]string) {
	t.Helper()
	var value string
	var found bool
	for _, c := range containers {
		if c.Name != name {
			continue
		}
		for _, e := range c.Env {
			if e.Name == "OTEL_RESOURCE_ATTRIBUTES" {
				value, found = e.Value, true
			}
		}
	}
	if !found {
		t.Fatalf("container %q has no OTEL_RESOURCE_ATTRIBUTES env var", name)
	}
	attrs := map[string]string{}
	for _, kv := range strings.Split(value, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			attrs[k] = v
		}
	}
	for k, v := range want {
		if attrs[k] != v {
			t.Errorf("OTEL_RESOURCE_ATTRIBUTES[%s] on %q: got %q want %q (full: %q)", k, name, attrs[k], v, value)
		}
	}
}

func TestSandboxPoolReconciler_Autoscaling(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	p := readySandboxPlatform(ctx, t)

	pool := &agentsv1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "pool"), Namespace: testNs},
		Spec: agentsv1alpha1.SandboxPoolSpec{
			PlatformRef:          commonv1alpha1.LocalRef{Name: p.Name},
			EnvironmentID:        "env_test",
			EnvironmentKeySecret: sandboxEnvKeyRef(),
			APIKeySecret: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "sandbox-api"},
				Key:                  "api-key",
			},
		},
	}
	mustCreate(ctx, t, pool)
	reconcileSandboxPool(ctx, t, pool)

	var got agentsv1alpha1.SandboxPool
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: pool.Name, Namespace: pool.Namespace}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	// KEDA CRDs are absent in envtest; the ScaledObject step is tolerated
	// non-fatally, so the pool still settles Ready.
	if got.Status.Phase != phaseReady {
		t.Errorf("status.phase: got %q want phaseReady", got.Status.Phase)
	}
	// The metrics bridge Deployment must have landed in the tenant namespace.
	var bridge appsv1.Deployment
	bridgeKey := types.NamespacedName{Namespace: p.Status.Namespace, Name: "sandbox-" + pool.Name + "-metrics"}
	if err := k8sClient.Get(ctx, bridgeKey, &bridge); err != nil {
		t.Fatalf("metrics bridge Deployment not created: %v", err)
	}
}

// TestSandboxPool_Deletion: deleting a pool takes its workers and its metrics bridge, a
// Deployment and a NetworkPolicy each, and the bridge's Service out of its Platform's
// namespace.
func TestSandboxPool_Deletion(t *testing.T) {
	deletionRemovesTheWorkload(t, 5, func(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) *agentsv1alpha1.SandboxPool {
		pool := &agentsv1alpha1.SandboxPool{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "pool"), Namespace: testNs},
			Spec: agentsv1alpha1.SandboxPoolSpec{
				PlatformRef:          commonv1alpha1.LocalRef{Name: p.Name},
				EnvironmentID:        "env_test",
				EnvironmentKeySecret: sandboxEnvKeyRef(),
				APIKeySecret: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "sandbox-api"},
					Key:                  "api-key",
				},
			},
		}
		mustCreate(ctx, t, pool)
		return pool
	}, reconcileSandboxPool)
}

// TestSandboxPool_StopsWithPlatform: suspending a Platform stops its running pools.
func TestSandboxPool_StopsWithPlatform(t *testing.T) {
	sandboxPoolsFollow(t, phaseReady, phaseSuspended)
}

// TestSandboxPool_ReturnsWithPlatform: lifting a Platform's suspension brings back
// the pools it stopped.
func TestSandboxPool_ReturnsWithPlatform(t *testing.T) {
	sandboxPoolsFollow(t, phaseSuspended, phaseReady)
}

// sandboxPoolsFollow moves a Platform from one phase to another while the pools'
// controller runs in a manager. Two pools, one with autoscaling and one without,
// have to follow it with no change to either.
func sandboxPoolsFollow(t *testing.T, from, to string) {
	t.Helper()
	ctx := context.Background()
	ensureNs(ctx, t)
	p := readySandboxPlatform(ctx, t)
	platformBecomes := func(phase string) {
		t.Helper()
		p.Status.Phase = phase
		if err := k8sClient.Status().Update(ctx, p); err != nil {
			t.Fatalf("set the Platform %s: %v", phase, err)
		}
	}
	plain := &agentsv1alpha1.SandboxPool{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "plain"), Namespace: testNs},
		Spec: agentsv1alpha1.SandboxPoolSpec{
			PlatformRef:          commonv1alpha1.LocalRef{Name: p.Name},
			EnvironmentID:        "env_test",
			EnvironmentKeySecret: sandboxEnvKeyRef(),
		},
	}
	scaled := plain.DeepCopy()
	scaled.Name = uniqueName(t, "scaled")
	scaled.Spec.APIKeySecret = &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "sandbox-api"},
		Key:                  "api-key",
	}
	pools := []*agentsv1alpha1.SandboxPool{plain, scaled}

	// differs says how a pool differs from one that follows a Platform in phase.
	differs := func(pool *agentsv1alpha1.SandboxPool, phase string) error {
		var got agentsv1alpha1.SandboxPool
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), &got); err != nil {
			return err
		}
		if got.Status.Phase != phase {
			return fmt.Errorf("pool %s is %q, want %q", pool.Name, got.Status.Phase, phase)
		}
		find := func(name string, obj client.Object) error {
			return k8sClient.Get(ctx, types.NamespacedName{Namespace: p.Status.Namespace, Name: name}, obj)
		}
		worker := "sandbox-" + pool.Name
		if err := find(worker, &networkingv1.NetworkPolicy{}); err != nil {
			return fmt.Errorf("pool %s keeps its own policy whatever the phase: %w", pool.Name, err)
		}
		running := map[client.Object]string{&appsv1.Deployment{}: worker}
		if pool.Spec.APIKeySecret != nil {
			running[&appsv1.Deployment{}] = worker + "-metrics"
			running[&corev1.Service{}] = worker + "-metrics"
			running[&networkingv1.NetworkPolicy{}] = worker + "-metrics"
		}
		for obj, name := range running {
			err := find(name, obj)
			if phase == phaseReady && err != nil {
				return fmt.Errorf("pool %s lacks its %T %s: %w", pool.Name, obj, name, err)
			}
			if phase == phaseSuspended && !apierrors.IsNotFound(err) {
				return fmt.Errorf("pool %s still has its %T %s (%v)", pool.Name, obj, name, err)
			}
		}
		return nil
	}
	follow := func(phase string) {
		t.Helper()
		for _, pool := range pools {
			err := differs(pool, phase)
			for range 200 {
				if err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
				err = differs(pool, phase)
			}
			if err != nil {
				t.Errorf("ten seconds after the Platform was set %s: %v", phase, err)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}

	workers := map[*agentsv1alpha1.SandboxPool]*appsv1.Deployment{}
	for _, pool := range pools {
		mustCreate(ctx, t, pool)
		reconcileSandboxPool(ctx, t, pool)
		workers[pool] = &appsv1.Deployment{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: p.Status.Namespace, Name: "sandbox-" + pool.Name}, workers[pool]); err != nil {
			t.Fatalf("read the workers of pool %s: %v", pool.Name, err)
		}
	}
	if from == phaseSuspended {
		platformBecomes(phaseSuspended)
		for _, pool := range pools {
			reconcileSandboxPool(ctx, t, pool)
		}
	}
	follow(from)

	// A controller looks at every pool once as it starts, and that look could find
	// the change by itself. So it gets something to put right, and the Platform changes
	// once it has. The pools' status is right already, so nothing wakes them again.
	for _, pool := range pools {
		var err error
		if from == phaseReady {
			err = k8sClient.Delete(ctx, workers[pool])
		} else {
			err = k8sClient.Create(ctx, &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: workers[pool].Name, Namespace: workers[pool].Namespace},
				Spec:       workers[pool].Spec,
			})
		}
		if err != nil {
			t.Fatalf("set the workers of pool %s wrong: %v", pool.Name, err)
		}
	}
	mgr, err := ctrl.NewManager(cfg, manager.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Another test in this process registers a controller of the same name.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	r := newSandboxPoolReconciler()
	r.Client = mgr.GetClient()
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	running, stop := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(running) }()
	t.Cleanup(func() {
		stop()
		if err := <-stopped; err != nil {
			t.Errorf("the manager stopped with %v", err)
		}
	})
	follow(from)

	platformBecomes(to)
	follow(to)
}
