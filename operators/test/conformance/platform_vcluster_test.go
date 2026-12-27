/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
)

// Two different things that happen to spell the same word, named apart because
// conflating them is the mistake worth preventing: `vcluster` is a value of the
// Platform.spec.isolation enum, and it is also the name of the Helm chart and
// the ArgoCD release the vcluster isolation tier installs. A rename of either
// must not silently drag the other with it.
//
// They are constants rather than a `//nolint:goconst` because the suppression
// was order-dependent. goconst reports a repeated string at ONE occurrence, and
// which occurrence it picks moves with file processing order — so a nolint on
// one of them passed locally and failed in CI, on identical code with an
// identical linter version. A suppression that works by luck is worse than the
// lint it silences.
const (
	isolationVCluster   = "vcluster"
	vclusterChartName   = "vcluster"
	vclusterReleaseName = "vcluster"
)

// fakeVClusterFactory is the faked vcluster-client seam (the awsclients-fake
// idiom, one tier up): it returns an in-memory client standing in for the virtual
// cluster's API, so the target-client swap is exercised in envtest without a real
// vcluster. Readiness is driven not by this factory but by whether the test has
// seeded the synced host ServiceAccount (simulating vcluster's syncer) — which is
// exactly what the operator's discovery gates on.
type fakeVClusterFactory struct {
	vc client.Client
}

func (f *fakeVClusterFactory) ClientFor(_ context.Context, _ *platformv1alpha1.Platform) (client.Client, error) {
	return f.vc, nil
}
func (f *fakeVClusterFactory) Invalidate(_ *platformv1alpha1.Platform) {}

// minimal parseable kubeconfig for the vc-<name> Secret so ensureVClusterClusterSecret
// (clientcmd) can build the ArgoCD cluster registration.
const fakeVClusterKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: vc
  cluster:
    server: https://vcluster.example.svc
    insecure-skip-tls-verify: true
contexts:
- name: vc
  context: {cluster: vc, user: vc}
current-context: vc
users:
- name: vc
  user:
    token: fake-token
`

func newVClusterPlatformReconciler(vc client.Client) *controller.PlatformReconciler {
	return &controller.PlatformReconciler{
		Client:      k8sClient,
		Scheme:      scheme,
		Concurrency: 1,
		VCluster:    &fakeVClusterFactory{vc: vc},
		VClusterCfg: controller.VClusterConfig{
			ChartRepoURL: "https://charts.loft.sh",
			ChartVersion: "0.36.1",
		},
	}
}

// newFakeVCluster builds the in-memory stand-in for a Platform's virtual cluster,
// on the same scheme as the host so corev1 objects (namespace, ServiceAccount)
// round-trip.
func newFakeVCluster() client.Client {
	return fake.NewClientBuilder().WithScheme(scheme).Build()
}

// seedSyncedSA simulates vcluster's syncer landing the translated tenant-runtime
// SA on the host, so the operator's discovery + Pod Identity binding can proceed.
func seedSyncedSA(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
	t.Helper()
	ns := controller.PlatformNamespace(p)
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      controller.SyncedHostSAName(ns),
			Namespace: ns,
			Labels:    map[string]string{"vcluster.loft.sh/managed-by": isolationVCluster},
			Annotations: map[string]string{
				"vcluster.loft.sh/object-name":      "tenant-runtime",
				"vcluster.loft.sh/object-namespace": ns,
			},
		},
	}
	if err := k8sClient.Create(ctx, sa); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("seed synced SA: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, sa) })
}

// seedVClusterKubeconfig seeds the vc-<name> kubeconfig Secret the operator reads
// to register the vcluster as an ArgoCD destination.
func seedVClusterKubeconfig(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "vc-vcluster", Namespace: controller.PlatformNamespace(p)},
		Data:       map[string][]byte{"config": []byte(fakeVClusterKubeconfig)},
	}
	if err := k8sClient.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("seed vcluster kubeconfig: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, secret) })
}

func reconcileVCluster(ctx context.Context, t *testing.T, r *controller.PlatformReconciler, p *platformv1alpha1.Platform) ctrl.Result {
	t.Helper()
	var res ctrl.Result
	var err error
	for i := 0; i < 6; i++ {
		res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
		if err != nil {
			t.Fatalf("vcluster reconcile attempt %d: %v", i+1, err)
		}
		if res.RequeueAfter == 0 {
			return res
		}
	}
	return res
}

// TestPlatformReconciler_VClusterTier_ObservablyChangesReconciliation is the core
// acceptance test: isolation: vcluster must change what the operator provisions.
// It asserts the operator declares the vcluster as an ArgoCD Application, drives
// the tenant ServiceAccount into the virtual cluster (not the host), registers
// the ArgoCD destination, keeps every host containment primitive on the host, and
// surfaces VClusterReady.
func TestPlatformReconciler_VClusterTier_ObservablyChangesReconciliation(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "vc"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "ops", Tenant: "acme",
			Budget:    platformv1alpha1.BudgetRef{Name: "x"},
			Identity:  platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Isolation: isolationVCluster,
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	// Pre-create the tenant namespace so the seeded Secret/SA have somewhere to
	// live (the reconciler's ensureNamespace is idempotent over it).
	if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("pre-create tenant namespace: %v", err)
	}

	// Simulate the vcluster being up (kubeconfig published) and the syncer having
	// landed the translated tenant-runtime SA on the host.
	seedVClusterKubeconfig(ctx, t, p)
	seedSyncedSA(ctx, t, p)

	vc := newFakeVCluster()
	r := newVClusterPlatformReconciler(vc)
	reconcileVCluster(ctx, t, r, p)

	// 1. The vcluster is declared as an ArgoCD Application with the right source.
	// Looked up by the platform label (its name is hash-truncated for long names).
	appList := &unstructured.UnstructuredList{}
	appList.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "ApplicationList"})
	if err := k8sClient.List(ctx, appList, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil {
		t.Fatalf("list vcluster Applications: %v", err)
	}
	if len(appList.Items) != 1 {
		t.Fatalf("expected exactly one vcluster ArgoCD Application for the platform, got %d", len(appList.Items))
	}
	app := &appList.Items[0]
	chart, _, _ := unstructured.NestedString(app.Object, "spec", "source", "chart")
	if chart != vclusterChartName {
		t.Errorf("Application source chart: got %q want vcluster", chart)
	}
	releaseName, _, _ := unstructured.NestedString(app.Object, "spec", "source", "helm", "releaseName")
	if releaseName != vclusterReleaseName {
		t.Errorf("Application helm releaseName: got %q want vcluster (must equal the syncer suffix)", releaseName)
	}
	saSyncOn, _, _ := unstructured.NestedBool(app.Object, "spec", "source", "helm", "valuesObject", "sync", "toHost", "serviceAccounts", "enabled")
	if !saSyncOn {
		t.Error("vcluster values must set sync.toHost.serviceAccounts.enabled=true (the Pod Identity mechanism)")
	}
	destNS, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "namespace")
	if destNS != tenantNS {
		t.Errorf("Application destination namespace: got %q want %q", destNS, tenantNS)
	}

	// 1b. The vcluster Application syncs through a project of its own, not the
	//     Platform's, admitting the vcluster chart's repository alone and naming
	//     the vcluster Application's identity for the tenant namespace.
	projectName, _, _ := unstructured.NestedString(app.Object, "spec", "project")
	if projectName == "" || projectName == p.Name {
		t.Errorf("the vcluster Application syncs through project %q, want one of its own, not the Platform's", projectName)
	} else {
		project := &unstructured.Unstructured{}
		project.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProject"})
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: projectName, Namespace: "argocd"}, project); err != nil {
			t.Errorf("the vcluster Application's project %s was not written: %v", projectName, err)
		} else {
			repos, _, _ := unstructured.NestedStringSlice(project.Object, "spec", "sourceRepos")
			if want := []string{r.VClusterCfg.ChartRepoURL}; !slices.Equal(repos, want) {
				t.Errorf("the vcluster project admits repositories %v, want the vcluster chart's alone, %v", repos, want)
			}
			accounts, _, _ := unstructured.NestedSlice(project.Object, "spec", "destinationServiceAccounts")
			want := []interface{}{map[string]interface{}{
				"server": "https://kubernetes.default.svc", "namespace": tenantNS, "defaultServiceAccount": "argocd-vcluster-sync",
			}}
			if !reflect.DeepEqual(accounts, want) {
				t.Errorf("the vcluster project's destinationServiceAccounts are %v, want %v", accounts, want)
			}
		}
	}

	// 2. The tenant ServiceAccount landed in the VIRTUAL cluster (target-client
	//    swap), NOT on the host — the whole point of the tier.
	var vcSA corev1.ServiceAccount
	if err := vc.Get(ctx, types.NamespacedName{Name: "tenant-runtime", Namespace: tenantNS}, &vcSA); err != nil {
		t.Errorf("tenant-runtime SA should exist in the virtual cluster: %v", err)
	}
	var hostSA corev1.ServiceAccount
	err := k8sClient.Get(ctx, types.NamespacedName{Name: "tenant-runtime", Namespace: tenantNS}, &hostSA)
	if err == nil {
		t.Error("tenant-runtime SA must NOT be created directly on the host in the vcluster tier (it syncs from the vcluster under a translated name)")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error getting host tenant-runtime SA: %v", err)
	}

	// 2b. The Argo CD sync identities: on the host, the vcluster Application's
	//     alone, bound to what installing the vcluster takes; the tenant's
	//     Applications sync into the vcluster only, as a ServiceAccount inside
	//     it holding its cluster-admin, and the Platform's project names no
	//     destination on the host.
	var syncBinding rbacv1.RoleBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "argocd-vcluster-sync", Namespace: tenantNS}, &syncBinding); err != nil {
		t.Errorf("the host RoleBinding for argocd-vcluster-sync was not written: %v", err)
	} else if syncBinding.RoleRef.Name != "eks-agent-platform-vcluster-sync" {
		t.Errorf("the host RoleBinding for argocd-vcluster-sync binds %q, want eks-agent-platform-vcluster-sync", syncBinding.RoleRef.Name)
	}
	for _, obj := range []client.Object{&rbacv1.RoleBinding{}, &corev1.ServiceAccount{}} {
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "argocd-sync", Namespace: tenantNS}, obj); !apierrors.IsNotFound(err) {
			t.Errorf("the host's argocd-sync %T on the vcluster tier: %v, want none", obj, err)
		}
	}
	platformProject := &unstructured.Unstructured{}
	platformProject.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProject"})
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: "argocd"}, platformProject); err != nil {
		t.Errorf("the Platform's project was not written: %v", err)
	} else {
		destinations, _, _ := unstructured.NestedSlice(platformProject.Object, "spec", "destinations")
		for _, raw := range destinations {
			if d, _ := raw.(map[string]interface{}); d["server"] == "https://kubernetes.default.svc" {
				t.Errorf("the Platform's project on the vcluster tier allows the host destination %v, want its vcluster alone", d)
			}
		}
		if len(destinations) != 1 {
			t.Errorf("the Platform's project allows %d destinations, want its vcluster alone: %v", len(destinations), destinations)
		}
	}
	var vcSyncSA corev1.ServiceAccount
	if err := vc.Get(ctx, types.NamespacedName{Name: "argocd-sync", Namespace: "kube-system"}, &vcSyncSA); err != nil {
		t.Errorf("the sync ServiceAccount was not written inside the vcluster: %v", err)
	}
	var vcSyncBinding rbacv1.ClusterRoleBinding
	if err := vc.Get(ctx, types.NamespacedName{Name: "eks-agent-platform-argocd-sync"}, &vcSyncBinding); err != nil {
		t.Errorf("the sync ClusterRoleBinding was not written inside the vcluster: %v", err)
	} else if vcSyncBinding.RoleRef.Name != "cluster-admin" {
		t.Errorf("the vcluster's sync binding binds %q, want cluster-admin", vcSyncBinding.RoleRef.Name)
	}

	// 3. Host containment primitives still exist on the host (unchanged, and now
	//    load-bearing as the layer that bounds the vcluster's pods from outside).
	var q corev1.ResourceQuota
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "tenant-default", Namespace: tenantNS}, &q); err != nil {
		t.Errorf("host ResourceQuota missing in vcluster tier: %v", err)
	}
	var np networkingv1.NetworkPolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "tenant-egress", Namespace: tenantNS}, &np); err != nil {
		t.Errorf("host default-deny/egress NetworkPolicy missing in vcluster tier: %v", err)
	}
	var tenantNSObj corev1.Namespace
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: tenantNS}, &tenantNSObj); err != nil {
		t.Fatalf("host tenant namespace missing: %v", err)
	}
	if tenantNSObj.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Error("host tenant namespace must still enforce PSS restricted")
	}

	// 4. The vcluster is registered as an ArgoCD cluster destination.
	var secrets corev1.SecretList
	if err := k8sClient.List(ctx, &secrets, client.InNamespace("argocd"), client.MatchingLabels{
		"argocd.argoproj.io/secret-type": "cluster",
		"agents.nanohype.dev/platform":   p.Name,
	}); err != nil {
		t.Fatalf("list vcluster cluster Secrets: %v", err)
	}
	if len(secrets.Items) != 1 {
		t.Errorf("expected exactly one ArgoCD cluster Secret registering the vcluster, got %d", len(secrets.Items))
	} else if string(secrets.Items[0].Data["server"]) == "" {
		t.Error("cluster Secret missing server endpoint")
	}

	// 5. VClusterReady=True + Ready phase.
	var got platformv1alpha1.Platform
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: p.Namespace}, &got); err != nil {
		t.Fatalf("get platform: %v", err)
	}
	if got.Status.Phase != phaseReady {
		t.Errorf("status.phase: got %q want Ready", got.Status.Phase)
	}
	if !hasConditionTrue(got.Status.Conditions, "VClusterReady") {
		t.Errorf("expected VClusterReady=True; conditions: %+v", got.Status.Conditions)
	}
}

// TestPlatformReconciler_VClusterTier_RequeuesUntilSyncedNoDowngrade proves the
// fail-closed property: before the syncer has landed the tenant SA on the host,
// the vcluster-tier Platform stays Provisioning with VClusterReady=False and does
// NOT create a host-side tenant-runtime SA — it never silently downgrades to
// namespace isolation.
func TestPlatformReconciler_VClusterTier_RequeuesUntilSyncedNoDowngrade(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "vc"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "ops", Tenant: "acme",
			Budget:    platformv1alpha1.BudgetRef{Name: "x"},
			Identity:  platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Isolation: isolationVCluster,
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })

	// Pre-create the tenant namespace so the seeded Secret/SA have somewhere to
	// live (the reconciler's ensureNamespace is idempotent over it).
	if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("pre-create tenant namespace: %v", err)
	}

	seedVClusterKubeconfig(ctx, t, p)
	// deliberately DO NOT seed the synced SA — the syncer hasn't run yet.

	vc := newFakeVCluster()
	r := newVClusterPlatformReconciler(vc)
	res := reconcileVCluster(ctx, t, r, p)
	if res.RequeueAfter == 0 {
		t.Error("expected a requeue while the vcluster tier is still converging")
	}

	var got platformv1alpha1.Platform
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: p.Namespace}, &got); err != nil {
		t.Fatalf("get platform: %v", err)
	}
	if got.Status.Phase == phaseReady {
		t.Errorf("vcluster-tier Platform must not be Ready before the SA syncs; got phase %q", got.Status.Phase)
	}
	if c := apimeta.FindStatusCondition(got.Status.Conditions, "VClusterReady"); c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Provisioning" {
		t.Errorf("the VClusterReady condition before the vcluster is fully up is %+v, want False for Provisioning", c)
	}
	if c := apimeta.FindStatusCondition(got.Status.Conditions, "ClusterScopedKindsAdmitted"); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("the ClusterScopedKindsAdmitted condition before the vcluster is fully up is %+v, want False, since Argo CD's impersonation is off", c)
	}
	// No silent downgrade: the host tenant-runtime SA must not be created.
	var hostSA corev1.ServiceAccount
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "tenant-runtime", Namespace: tenantNS}, &hostSA); err == nil {
		t.Error("host tenant-runtime SA created while converging — that is a silent downgrade to namespace isolation")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestPlatformReconciler_VClusterTier_TeardownReadiesAnEarlierApplication: a
// vcluster Application as operator 0.8.1 wrote it, in the Platform's project and
// with no resources finalizer, is deleted with its Platform before any reconcile
// under this operator. Teardown gives it the finalizer and its own project
// before deleting it, so Argo CD uninstalls the release, and holds until Argo
// CD has; deleting it as it stood would have left the release running and the
// drain gate waiting forever.
func TestPlatformReconciler_VClusterTier_TeardownReadiesAnEarlierApplication(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "vcold"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "ops", Tenant: "acme",
			Budget:    platformv1alpha1.BudgetRef{Name: "x"},
			Identity:  platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Isolation: isolationVCluster,
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })
	if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("pre-create tenant namespace: %v", err)
	}
	seedVClusterKubeconfig(ctx, t, p)
	seedSyncedSA(ctx, t, p)
	r := newVClusterPlatformReconciler(newFakeVCluster())
	reconcileVCluster(ctx, t, r, p)

	// Put the Application back as operator 0.8.1 wrote it.
	apps := &unstructured.UnstructuredList{}
	apps.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "ApplicationList"})
	if err := k8sClient.List(ctx, apps, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil || len(apps.Items) != 1 {
		t.Fatalf("list the vcluster Application: %v, %d found, want 1", err, len(apps.Items))
	}
	app := &apps.Items[0]
	appKey := client.ObjectKeyFromObject(app)
	ownProject, _, _ := unstructured.NestedString(app.Object, "spec", "project")
	app.SetFinalizers(nil)
	if err := unstructured.SetNestedField(app.Object, p.Name, "spec", "project"); err != nil {
		t.Fatalf("set the earlier project: %v", err)
	}
	if err := k8sClient.Update(ctx, app); err != nil {
		t.Fatalf("write the Application as operator 0.8.1 wrote it: %v", err)
	}

	if err := k8sClient.Delete(ctx, p); err != nil {
		t.Fatalf("delete platform: %v", err)
	}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("the first teardown pass: %v, requeue %v; want it held", err, res.RequeueAfter)
	}
	deleting := &unstructured.Unstructured{}
	deleting.SetGroupVersionKind(app.GroupVersionKind())
	if err := k8sClient.Get(ctx, appKey, deleting); err != nil {
		t.Fatalf("the vcluster Application is gone, uninstalled by nothing: %v", err)
	}
	if deleting.GetDeletionTimestamp() == nil || !slices.Contains(deleting.GetFinalizers(), argoCDResourcesFinalizer) {
		t.Errorf("the vcluster Application: deleting %v, finalizers %v; want it deleting, held by %s",
			deleting.GetDeletionTimestamp() != nil, deleting.GetFinalizers(), argoCDResourcesFinalizer)
	}
	if project, _, _ := unstructured.NestedString(deleting.Object, "spec", "project"); project != ownProject {
		t.Errorf("the vcluster Application uninstalls through project %q, want its own, %q", project, ownProject)
	}

	// Argo CD finishes: the synced objects are drained and it drops its finalizer.
	syncedSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: controller.SyncedHostSAName(tenantNS), Namespace: tenantNS}}
	if err := k8sClient.Delete(ctx, syncedSA); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("drain synced SA: %v", err)
	}
	deleting.SetFinalizers(slices.DeleteFunc(deleting.GetFinalizers(), func(f string) bool { return f == argoCDResourcesFinalizer }))
	if err := k8sClient.Update(ctx, deleting); err != nil {
		t.Fatalf("drop the finalizer as Argo CD does: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}); err != nil {
		t.Fatalf("the teardown pass once Argo CD is done: %v", err)
	}
	if err := k8sClient.Get(ctx, appKey, deleting); !apierrors.IsNotFound(err) {
		t.Errorf("the vcluster Application after teardown: %v, want it gone", err)
	}
}

// TestPlatformReconciler_VClusterTier_TeardownBeforeAnyReconcileWritesWhatItNeeds:
// an operator upgraded from 0.8.1 can meet a vcluster-tier Platform first as a
// deletion, before any pass of its own has written the vcluster project or the
// vcluster Application's identity. Operator 0.8.1 wrote neither, and left the
// Application in the Platform's project without Argo CD's resources finalizer.
// The teardown's first pass writes the project and the identity, then gives
// the Application both before it deletes it, so Argo CD uninstalls the release
// through a project that permits its objects.
func TestPlatformReconciler_VClusterTier_TeardownBeforeAnyReconcileWritesWhatItNeeds(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "vcpre"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "ops", Tenant: "acme",
			Budget:    platformv1alpha1.BudgetRef{Name: "x"},
			Identity:  platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Isolation: isolationVCluster,
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })
	if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("pre-create tenant namespace: %v", err)
	}
	seedVClusterKubeconfig(ctx, t, p)
	seedSyncedSA(ctx, t, p)
	// One pass writes what operator 0.8.1's passes also left: the Platform's
	// finalizer, its namespace and the vcluster Application.
	r := newVClusterPlatformReconciler(newFakeVCluster())
	reconcileVCluster(ctx, t, r, p)

	// Take back what this operator writes and 0.8.1 did not: the vcluster
	// project and the Application's identity. Put the Application back as 0.8.1
	// wrote it.
	apps := &unstructured.UnstructuredList{}
	apps.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "ApplicationList"})
	if err := k8sClient.List(ctx, apps, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil || len(apps.Items) != 1 {
		t.Fatalf("list the vcluster Application: %v, %d found, want 1", err, len(apps.Items))
	}
	app := &apps.Items[0]
	appKey := client.ObjectKeyFromObject(app)
	ownProject, _, _ := unstructured.NestedString(app.Object, "spec", "project")
	project := &unstructured.Unstructured{}
	project.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProject"})
	project.SetName(ownProject)
	project.SetNamespace("argocd")
	identity := types.NamespacedName{Name: "argocd-vcluster-sync", Namespace: tenantNS}
	for _, obj := range []client.Object{
		project,
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: identity.Name, Namespace: identity.Namespace}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: identity.Name, Namespace: identity.Namespace}},
	} {
		if err := k8sClient.Delete(ctx, obj); err != nil {
			t.Fatalf("remove %T %s, which operator 0.8.1 did not write: %v", obj, obj.GetName(), err)
		}
	}
	app.SetFinalizers(nil)
	if err := unstructured.SetNestedField(app.Object, p.Name, "spec", "project"); err != nil {
		t.Fatalf("set the earlier project: %v", err)
	}
	if err := k8sClient.Update(ctx, app); err != nil {
		t.Fatalf("write the Application as operator 0.8.1 wrote it: %v", err)
	}

	if err := k8sClient.Delete(ctx, p); err != nil {
		t.Fatalf("delete platform: %v", err)
	}
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("the first teardown pass: %v, requeue %v; want it held", err, res.RequeueAfter)
	}
	written := &unstructured.Unstructured{}
	written.SetGroupVersionKind(project.GroupVersionKind())
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: ownProject, Namespace: "argocd"}, written); err != nil {
		t.Errorf("the vcluster project at the first teardown pass: %v, want it written", err)
	}
	if err := k8sClient.Get(ctx, identity, &corev1.ServiceAccount{}); err != nil {
		t.Errorf("the vcluster Application's ServiceAccount at the first teardown pass: %v, want it written", err)
	}
	var binding rbacv1.RoleBinding
	if err := k8sClient.Get(ctx, identity, &binding); err != nil {
		t.Errorf("the vcluster Application's RoleBinding at the first teardown pass: %v, want it written", err)
	} else if binding.RoleRef.Name != "eks-agent-platform-vcluster-sync" {
		t.Errorf("the vcluster Application's RoleBinding binds %q, want eks-agent-platform-vcluster-sync", binding.RoleRef.Name)
	}
	deleting := &unstructured.Unstructured{}
	deleting.SetGroupVersionKind(app.GroupVersionKind())
	if err := k8sClient.Get(ctx, appKey, deleting); err != nil {
		t.Fatalf("the vcluster Application is gone, uninstalled by nothing: %v", err)
	}
	if deleting.GetDeletionTimestamp() == nil || !slices.Contains(deleting.GetFinalizers(), argoCDResourcesFinalizer) {
		t.Errorf("the vcluster Application: deleting %v, finalizers %v; want it deleting, held by %s",
			deleting.GetDeletionTimestamp() != nil, deleting.GetFinalizers(), argoCDResourcesFinalizer)
	}
	if got, _, _ := unstructured.NestedString(deleting.Object, "spec", "project"); got != ownProject {
		t.Errorf("the vcluster Application uninstalls through project %q, want its own, %q", got, ownProject)
	}

	// Argo CD finishes: the synced objects are drained and it drops its finalizer.
	syncedSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: controller.SyncedHostSAName(tenantNS), Namespace: tenantNS}}
	if err := k8sClient.Delete(ctx, syncedSA); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("drain synced SA: %v", err)
	}
	deleting.SetFinalizers(slices.DeleteFunc(deleting.GetFinalizers(), func(f string) bool { return f == argoCDResourcesFinalizer }))
	if err := k8sClient.Update(ctx, deleting); err != nil {
		t.Fatalf("drop the finalizer as Argo CD does: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}); err != nil {
		t.Fatalf("the teardown pass once Argo CD is done: %v", err)
	}
	if err := k8sClient.Get(ctx, appKey, deleting); !apierrors.IsNotFound(err) {
		t.Errorf("the vcluster Application after teardown: %v, want it gone", err)
	}
}

// TestTerminatingNamespaceRefusalCarriesItsCause: the vcluster teardown does
// not wait on writing the vcluster Application's identity into a tenant
// namespace that is being deleted, and tells that refusal by the cause the API
// server attaches to it. The controller's unit tests fake the refusal in this
// shape; this is the API server's own. Nothing finalizes a namespace here, so
// one deleted stays terminating.
func TestTerminatingNamespaceRefusalCarriesItsCause(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "terminating")}}
	mustCreate(ctx, t, ns)
	if err := k8sClient.Delete(ctx, ns); err != nil {
		t.Fatalf("delete the namespace: %v", err)
	}
	err := k8sClient.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "argocd-vcluster-sync", Namespace: ns.Name}})
	if !apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
		t.Errorf("creating in a terminating namespace: %v, want a refusal carrying %s", err, corev1.NamespaceTerminatingCause)
	}
}

// TestPlatformReconciler_VClusterTier_FinalizerTearsDownInOrder proves the
// finalizer-gated teardown: on delete the operator removes the ArgoCD cluster
// Secret and the vcluster Application, and only completes (drops the finalizer,
// deletes the tenant namespace) once no vcluster-managed host objects linger and
// Argo CD has finished uninstalling the release through the vcluster project.
func TestPlatformReconciler_VClusterTier_FinalizerTearsDownInOrder(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "vcdel"), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona: "ops", Tenant: "acme",
			Budget:    platformv1alpha1.BudgetRef{Name: "x"},
			Identity:  platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Isolation: isolationVCluster,
		},
	}
	mustCreate(ctx, t, p)
	tenantNS := controller.PlatformNamespace(p)
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}) })
	if err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNS}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("pre-create tenant namespace: %v", err)
	}
	seedVClusterKubeconfig(ctx, t, p)
	seedSyncedSA(ctx, t, p)

	vc := newFakeVCluster()
	r := newVClusterPlatformReconciler(vc)
	reconcileVCluster(ctx, t, r, p)

	// The vcluster Application carries Argo CD's resources finalizer, so deleting
	// it uninstalls the release, and names the project Argo CD does that through.
	apps := &unstructured.UnstructuredList{}
	apps.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "ApplicationList"})
	if err := k8sClient.List(ctx, apps, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil || len(apps.Items) != 1 {
		t.Fatalf("list the vcluster Application: %v, %d found, want 1", err, len(apps.Items))
	}
	appKey := client.ObjectKeyFromObject(&apps.Items[0])
	if !slices.Contains(apps.Items[0].GetFinalizers(), argoCDResourcesFinalizer) {
		t.Errorf("the vcluster Application's finalizers are %v, want %s: without it, deleting the Application leaves the release running",
			apps.Items[0].GetFinalizers(), argoCDResourcesFinalizer)
	}
	projectName, _, _ := unstructured.NestedString(apps.Items[0].Object, "spec", "project")
	vclusterProjectRemains := func() bool {
		t.Helper()
		project := &unstructured.Unstructured{}
		project.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProject"})
		err := k8sClient.Get(ctx, types.NamespacedName{Name: projectName, Namespace: "argocd"}, project)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("get the vcluster project: %v", err)
		}
		return err == nil
	}

	// A sync, or a hand, removed the vcluster Application's identity before the
	// teardown. Argo CD uninstalls the release as that identity once sync
	// impersonation is on, so the first finalizer pass writes it again.
	identity := types.NamespacedName{Name: "argocd-vcluster-sync", Namespace: tenantNS}
	if err := k8sClient.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: identity.Name, Namespace: identity.Namespace}}); err != nil {
		t.Fatalf("remove the vcluster Application's binding: %v", err)
	}

	// Delete the Platform — the finalizer must gate teardown.
	if err := k8sClient.Delete(ctx, p); err != nil {
		t.Fatalf("delete platform: %v", err)
	}

	// First finalizer pass: the seeded synced SA still lingers, so the drain gate
	// must hold the finalizer (requeue, not complete).
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
	if err != nil {
		t.Fatalf("finalizer reconcile (drain pending): %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Error("teardown must not complete while vcluster-managed host objects linger")
	}
	var stillThere platformv1alpha1.Platform
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: p.Namespace}, &stillThere); err != nil {
		t.Fatalf("platform should still exist while drain is pending: %v", err)
	}
	rb := &rbacv1.RoleBinding{}
	if err := k8sClient.Get(ctx, identity, rb); err != nil || rb.RoleRef.Name != "eks-agent-platform-vcluster-sync" {
		t.Errorf("the vcluster Application's binding after the first teardown pass: %v, roleRef %+v, want it written again", err, rb.RoleRef)
	}
	// The Application is deleting, held by Argo CD's finalizer until the release
	// is uninstalled.
	deleting := &unstructured.Unstructured{}
	deleting.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"})
	if err := k8sClient.Get(ctx, appKey, deleting); err != nil || deleting.GetDeletionTimestamp() == nil {
		t.Fatalf("the vcluster Application should be deleting, held by Argo CD's finalizer: %v", err)
	}

	// Simulate the garbage collector removing what the syncer created, which
	// the vcluster's Service owns: the synced host SA is drained.
	syncedSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: controller.SyncedHostSAName(tenantNS), Namespace: tenantNS}}
	if err := k8sClient.Delete(ctx, syncedSA); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("drain synced SA: %v", err)
	}

	// Second finalizer pass: the drain gate passes, but Argo CD still holds the
	// Application, so the teardown holds and keeps the project Argo CD needs.
	res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
	if err != nil {
		t.Fatalf("finalizer reconcile (Argo CD uninstalling): %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Error("teardown must not complete while Argo CD is still uninstalling the vcluster Application")
	}
	if !vclusterProjectRemains() {
		t.Error("the vcluster project was deleted while Argo CD still needs it to uninstall the release")
	}

	// Simulate Argo CD finishing: the release is uninstalled, and it drops its
	// finalizer.
	if err := k8sClient.Get(ctx, appKey, deleting); err != nil {
		t.Fatalf("get the vcluster Application: %v", err)
	}
	deleting.SetFinalizers(slices.DeleteFunc(deleting.GetFinalizers(), func(f string) bool { return f == argoCDResourcesFinalizer }))
	if err := k8sClient.Update(ctx, deleting); err != nil {
		t.Fatalf("drop the finalizer as Argo CD does: %v", err)
	}

	// Third finalizer pass: both gates pass, and teardown completes.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}); err != nil {
		t.Fatalf("finalizer reconcile (drain clear, Application gone): %v", err)
	}

	// The vcluster Application and the ArgoCD cluster Secret are gone.
	appList := &unstructured.UnstructuredList{}
	appList.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "ApplicationList"})
	if err := k8sClient.List(ctx, appList, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil {
		t.Fatalf("list Applications post-teardown: %v", err)
	}
	if len(appList.Items) != 0 {
		t.Errorf("vcluster Application not deleted on teardown: %d remain", len(appList.Items))
	}
	var secrets corev1.SecretList
	if err := k8sClient.List(ctx, &secrets, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil {
		t.Fatalf("list cluster Secrets post-teardown: %v", err)
	}
	if len(secrets.Items) != 0 {
		t.Errorf("vcluster ArgoCD cluster Secret not deleted on teardown: %d remain", len(secrets.Items))
	}
	// Both of the Platform's projects are gone: its own, and the vcluster
	// Application's, removed once both gates passed.
	projects := &unstructured.UnstructuredList{}
	projects.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "AppProjectList"})
	if err := k8sClient.List(ctx, projects, client.InNamespace("argocd"), client.MatchingLabels{"agents.nanohype.dev/platform": p.Name}); err != nil {
		t.Fatalf("list AppProjects post-teardown: %v", err)
	}
	if len(projects.Items) != 0 {
		t.Errorf("%d of the Platform's AppProjects remain after teardown, want none", len(projects.Items))
	}
	// The Platform finalizer dropped (object gone).
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: p.Name, Namespace: p.Namespace}, &platformv1alpha1.Platform{}); err == nil {
		t.Error("Platform should be gone after finalizer completes")
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error getting deleted platform: %v", err)
	}
}

// argoCDResourcesFinalizer is the finalizer Argo CD cascades an Application's
// deletion on. Without it, deleting the Application leaves its resources.
const argoCDResourcesFinalizer = "resources-finalizer.argocd.argoproj.io"

func hasConditionTrue(conds []metav1.Condition, condType string) bool {
	for _, c := range conds {
		if c.Type == condType && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}
