/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
)

// newPlatformReconciler returns a reconciler wired to the envtest client.
// Bypasses SetupWithManager (which builds a controller and watches) — the
// tests invoke Reconcile directly to assert per-step behavior.
func newPlatformReconciler() *controller.PlatformReconciler {
	return &controller.PlatformReconciler{
		Client:      k8sClient,
		Scheme:      scheme,
		Concurrency: 1,
	}
}

// reconcileOnce runs Reconcile up to maxAttempts times, requeue-tolerant.
// The platform reconciler intentionally returns Requeue=true on the first
// pass (after adding the finalizer) so a single Reconcile call isn't enough
// to reach Ready.
func reconcileOnce(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
	t.Helper()
	r := newPlatformReconciler()
	for i := 0; i < 5; i++ {
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
		if err != nil {
			t.Fatalf("reconcile attempt %d: %v", i+1, err)
		}
		if res.RequeueAfter == 0 {
			return
		}
	}
	t.Fatalf("reconcile did not converge in 5 attempts")
}

func getPlatform(ctx context.Context, t *testing.T, ns, name string) *platformv1alpha1.Platform {
	t.Helper()
	var got platformv1alpha1.Platform
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, &got); err != nil {
		t.Fatalf("get platform: %v", err)
	}
	return &got
}

func TestPlatformReconciler_CreatesTenantNamespaceWithPSS(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "p"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona:  "marketing",
			Tenant:   "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	reconcileOnce(ctx, t, p)

	var ns corev1.Namespace
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: tenantNS}, &ns); err != nil {
		t.Fatalf("get tenant namespace: %v", err)
	}
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("PSS enforce label: got %q want restricted", ns.Labels["pod-security.kubernetes.io/enforce"])
	}
	if ns.Labels["agents.nanohype.dev/platform"] != p.Name {
		t.Errorf("platform label: got %q want %q", ns.Labels["agents.nanohype.dev/platform"], p.Name)
	}
	if ns.Labels["agents.nanohype.dev/tenant"] != "acme" {
		t.Errorf("tenant label: got %q want acme", ns.Labels["agents.nanohype.dev/tenant"])
	}
}

func TestPlatformReconciler_InstallsResourceQuotaAndLimitRange(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "p"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona:  "ops",
			Tenant:   "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	reconcileOnce(ctx, t, p)

	var q corev1.ResourceQuota
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "tenant-default", Namespace: tenantNS}, &q); err != nil {
		t.Fatalf("get quota: %v", err)
	}
	if q.Spec.Hard.Pods().IsZero() {
		t.Errorf("quota pods limit not set")
	}

	var lr corev1.LimitRange
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "tenant-default", Namespace: tenantNS}, &lr); err != nil {
		t.Fatalf("get limitrange: %v", err)
	}
	if len(lr.Spec.Limits) == 0 || lr.Spec.Limits[0].Type != corev1.LimitTypeContainer {
		t.Errorf("limitrange not configured for Container type: got %+v", lr.Spec.Limits)
	}
}

func TestPlatformReconciler_InstallsNetworkPolicy(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "p"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "eng", Tenant: "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	reconcileOnce(ctx, t, p)

	var np networkingv1.NetworkPolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "tenant-egress", Namespace: tenantNS}, &np); err != nil {
		t.Fatalf("get networkpolicy: %v", err)
	}
	if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Errorf("policy types: got %+v want [Egress]", np.Spec.PolicyTypes)
	}
	if len(np.Spec.Egress) != 4 {
		t.Errorf("expected 4 egress rules (Pod Identity creds, DNS, model gateway, OTel); got %d", len(np.Spec.Egress))
	}
	// The envtest reconciler runs the default (empty) network engine, i.e. the
	// non-cilium path, so the Pod Identity creds endpoint (169.254.170.23:80) is
	// allowed here via the link-local ipBlock. Under the cilium engine a
	// CiliumNetworkPolicy carries this instead (covered by the unit tests).
	var hasCreds bool
	for _, rule := range np.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock != nil && peer.IPBlock.CIDR == "169.254.170.23/32" {
				hasCreds = true
			}
		}
	}
	if !hasCreds {
		t.Error("tenant-egress must allow egress to the Pod Identity creds endpoint 169.254.170.23/32")
	}
}

// TestPlatformReconciler_WritesTheSyncIdentity: a namespace-tier Platform's
// reconcile writes the ServiceAccount its AppProject names for Argo CD's syncs,
// bound in its namespace to what a tenant's Applications may write, so turning
// sync impersonation on leaves its syncs an identity to run as.
func TestPlatformReconciler_WritesTheSyncIdentity(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "p"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "eng", Tenant: "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	reconcileOnce(ctx, t, p)

	var sa corev1.ServiceAccount
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "argocd-sync", Namespace: tenantNS}, &sa); err != nil {
		t.Fatalf("the sync ServiceAccount was not written: %v", err)
	}
	var rb rbacv1.RoleBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "argocd-sync", Namespace: tenantNS}, &rb); err != nil {
		t.Fatalf("the sync RoleBinding was not written: %v", err)
	}
	if rb.RoleRef.Kind != "ClusterRole" || rb.RoleRef.Name != "eks-agent-platform-tenant-sync" {
		t.Errorf("the sync RoleBinding binds %+v, want ClusterRole eks-agent-platform-tenant-sync", rb.RoleRef)
	}

	// The project names that ServiceAccount under Argo CD's own schema, which
	// prunes a field it does not define, so a misnamed field reads back empty.
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProject"})
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: "argocd"}, ap); err != nil {
		t.Fatalf("the Platform's AppProject was not written: %v", err)
	}
	got, _, err := unstructured.NestedSlice(ap.Object, "spec", "destinationServiceAccounts")
	if err != nil {
		t.Fatalf("read the AppProject's destinationServiceAccounts: %v", err)
	}
	want := []interface{}{map[string]interface{}{
		"server": "https://kubernetes.default.svc", "namespace": tenantNS, "defaultServiceAccount": "argocd-sync",
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the AppProject's destinationServiceAccounts read back as %v, want %v", got, want)
	}
}

func TestPlatformReconciler_StatusGoesToReady(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "p"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "founder", Tenant: "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	reconcileOnce(ctx, t, p)

	got := getPlatform(ctx, t, p.Namespace, p.Name)
	if got.Status.Phase != phaseReady {
		t.Errorf("status.phase: got %q want Ready", got.Status.Phase)
	}
	if got.Status.Namespace != tenantNS {
		t.Errorf("status.namespace: got %q want %q", got.Status.Namespace, tenantNS)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("status.observedGeneration: got %d want %d", got.Status.ObservedGeneration, got.Generation)
	}
	// NamespaceReady condition should be True.
	var foundCondTrue bool
	for _, c := range got.Status.Conditions {
		if c.Type == "NamespaceReady" && c.Status == metav1.ConditionTrue {
			foundCondTrue = true
		}
	}
	if !foundCondTrue {
		t.Errorf("expected NamespaceReady=True condition; got %+v", got.Status.Conditions)
	}
}

// TestPlatformReconciler_ReportsDatastores proves the reconcile populates
// status.datastores with each declared datastore's identity (kind + ARN) and a
// per-datastore phase, while the top-level Phase reaches Ready on namespace +
// identity independent of the datastores (T6). Uses a short platform name so the
// platform+datastore name-length CEL admits the create.
func TestPlatformReconciler_ReportsDatastores(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: "pds-rec", Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona:  "eng",
			Tenant:   "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Datastores: []platformv1alpha1.DatastoreSpec{
				{Name: "main", Kind: platformv1alpha1.DatastoreRelational},
				{Name: "events", Kind: platformv1alpha1.DatastoreQueue},
			},
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	reconcileOnce(ctx, t, p)

	got := getPlatform(ctx, t, testNs, p.Name)
	if got.Status.Phase != phaseReady {
		t.Errorf("top-level phase: got %q want Ready (datastores must not gate it)", got.Status.Phase)
	}
	if len(got.Status.Datastores) != 2 {
		t.Fatalf("status.datastores: got %d entries want 2 (%+v)", len(got.Status.Datastores), got.Status.Datastores)
	}
	by := map[string]platformv1alpha1.DatastoreStatus{}
	for _, d := range got.Status.Datastores {
		by[d.Name] = d
	}
	if d := by["main"]; d.Kind != platformv1alpha1.DatastoreRelational || d.ARN == "" || d.Phase != phaseReady {
		t.Errorf("relational datastore status wrong: %+v", d)
	}
	if d := by["events"]; d.Kind != platformv1alpha1.DatastoreQueue || d.ARN == "" || d.Phase != phaseReady {
		t.Errorf("queue datastore status wrong: %+v", d)
	}
}

func TestPlatformReconciler_FinalizerCleansUpOnDelete(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "p"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "legal", Tenant: "acme",
			Budget:   platformv1alpha1.BudgetRef{Name: "x"},
			Identity: platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)

	// Reconcile to provision the tenant namespace.
	reconcileOnce(ctx, t, p)

	// Verify it's there.
	var ns corev1.Namespace
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: tenantNS}, &ns); err != nil {
		t.Fatalf("tenant ns missing after first reconcile: %v", err)
	}

	// Delete the Platform — should trigger finalizer cleanup of the tenant namespace.
	if err := k8sClient.Delete(ctx, p); err != nil {
		t.Fatalf("delete platform: %v", err)
	}
	// Run reconciler once more so the finalizer fires.
	r := newPlatformReconciler()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}); err != nil {
		t.Fatalf("finalizer reconcile: %v", err)
	}

	// Tenant namespace should be in Terminating state (or gone).
	err := k8sClient.Get(ctx, types.NamespacedName{Name: tenantNS}, &ns)
	if err == nil && ns.DeletionTimestamp.IsZero() {
		t.Errorf("expected tenant namespace to be Terminating or NotFound; still alive: %s", tenantNS)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		// NotFound is fine; Terminating with a DeletionTimestamp is also fine.
		// Any other error is a real problem.
		t.Logf("post-delete get: %v (treated as cleanup-in-progress)", err)
	}
}
