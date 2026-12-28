/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

var testVClusterCfg = VClusterConfig{ChartRepoURL: "https://charts.loft.sh", ChartVersion: "0.36.1"}

// noArgoCD answers every read and write of an Argo CD kind as the API server
// does when Argo CD's CRDs are not installed.
var noArgoCD = interceptor.Funcs{
	Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == appProjectGVK.Group {
			return &apimeta.NoKindMatchError{GroupKind: u.GroupVersionKind().GroupKind(), SearchedVersions: []string{"v1alpha1"}}
		}
		return c.Get(ctx, key, obj, opts...)
	},
	Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == appProjectGVK.Group {
			return &apimeta.NoKindMatchError{GroupKind: u.GroupVersionKind().GroupKind(), SearchedVersions: []string{"v1alpha1"}}
		}
		return c.Create(ctx, obj, opts...)
	},
	Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind().Group == appProjectGVK.Group {
			return &apimeta.NoKindMatchError{GroupKind: u.GroupVersionKind().GroupKind(), SearchedVersions: []string{"v1alpha1"}}
		}
		return c.Delete(ctx, obj, opts...)
	},
}

// vclusterProjectScheme is syncIdentityScheme with Argo CD's Application, which
// the vcluster Application is read back as.
func vclusterProjectScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := syncIdentityScheme(t)
	s.AddKnownTypeWithName(argoApplicationGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(argoApplicationGVK.GroupVersion().WithKind("ApplicationList"), &unstructured.UnstructuredList{})
	return s
}

func getVClusterProject(ctx context.Context, t *testing.T, c client.Client, p *platformv1alpha1.Platform) *unstructured.Unstructured {
	t.Helper()
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := c.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: vclusterProjectName(p)}, ap); err != nil {
		t.Fatalf("get the vcluster Application's project: %v", err)
	}
	return ap
}

// TestVClusterSyncProjectAdmitsTheChartAlone: the vcluster Application's project
// admits the pinned chart's repository and the tenant namespace alone, no
// cluster-scoped kind and none the Platform's project denies, and syncs as an
// identity of its own, bound to what the vcluster Application writes. That
// identity is not the tenant's, and the project is not the Platform's.
func TestVClusterSyncProjectAdmitsTheChartAlone(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s}
	p := syncIdentityPlatform(isolationVCluster)
	ns := PlatformNamespace(p)
	for range 2 {
		if err := r.ensureVClusterSyncProject(ctx, p, testVClusterCfg); err != nil {
			t.Fatalf("ensureVClusterSyncProject: %v", err)
		}
	}

	if vclusterProjectName(p) == p.Name {
		t.Fatalf("the vcluster Application's project is named %q, the Platform's own project's name", p.Name)
	}
	spec, _, _ := unstructured.NestedMap(getVClusterProject(ctx, t, cl, p).Object, "spec")
	for field, want := range map[string]interface{}{
		"sourceRepos":                []interface{}{testVClusterCfg.ChartRepoURL},
		"destinations":               []interface{}{map[string]interface{}{"server": hostClusterServer, "namespace": ns}},
		"namespaceResourceBlacklist": tenantDeniedNamespacedKinds(),
		"destinationServiceAccounts": []interface{}{map[string]interface{}{
			"server": hostClusterServer, "namespace": ns, "defaultServiceAccount": vclusterSyncServiceAccount,
		}},
	} {
		if !reflect.DeepEqual(spec[field], want) {
			t.Errorf("the vcluster project's %s is %v, want %v", field, spec[field], want)
		}
	}
	if got, ok := spec["clusterResourceWhitelist"]; ok {
		t.Errorf("the vcluster project admits cluster-scoped kinds %v, want none", got)
	}

	if err := cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: vclusterSyncServiceAccount}, &corev1.ServiceAccount{}); err != nil {
		t.Errorf("the vcluster Application's sync ServiceAccount was not written: %v", err)
	}
	rb := &rbacv1.RoleBinding{}
	if err := cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: vclusterSyncServiceAccount}, rb); err != nil {
		t.Fatalf("get the vcluster Application's sync RoleBinding: %v", err)
	}
	if want := (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: vclusterSyncClusterRole}); rb.RoleRef != want {
		t.Errorf("the vcluster Application's sync RoleBinding binds %+v, want %+v", rb.RoleRef, want)
	}
	if want := (rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: vclusterSyncServiceAccount, Namespace: ns}); len(rb.Subjects) != 1 || rb.Subjects[0] != want {
		t.Errorf("the vcluster Application's sync RoleBinding's subjects are %+v, want %+v alone", rb.Subjects, want)
	}
}

// TestVClusterSyncProjectCarriesTheSLOHold: an engaged burn-rate hold puts the
// same deny window on the vcluster Application's project as on the Platform's,
// from the same SLOPolicy state, and releasing it takes the window off both.
// With no hold the project carries no syncWindows key, and a refused read of
// the SLOPolicies fails the write rather than dropping a hold.
func TestVClusterSyncProjectCarriesTheSLOHold(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	sp := sloPolicyWithHold("acme-slo", p.Name, true)
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p, sp).
		WithStatusSubresource(&governancev1alpha1.SLOPolicy{}).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s}
	both := func() {
		t.Helper()
		if err := r.ensureAppProject(ctx, p); err != nil {
			t.Fatalf("ensureAppProject: %v", err)
		}
		if err := r.ensureVClusterSyncProject(ctx, p, testVClusterCfg); err != nil {
			t.Fatalf("ensureVClusterSyncProject: %v", err)
		}
	}
	both()
	held := readSyncWindows(t, r, vclusterProjectName(p))
	if len(held) != 1 || !isSLOHoldWindow(held[0].(map[string]interface{})) {
		t.Fatalf("the vcluster project's windows with an engaged hold are %v, want one deny window", held)
	}
	if platform := readSyncWindows(t, r, p.Name); !reflect.DeepEqual(held, platform) {
		t.Errorf("the vcluster project's windows %v differ from the Platform project's %v", held, platform)
	}

	sp.Status.HoldEngagedAt = nil
	if err := cl.Status().Update(ctx, sp); err != nil {
		t.Fatalf("release the hold: %v", err)
	}
	both()
	ap := getVClusterProject(ctx, t, cl, p)
	if windows, found, _ := unstructured.NestedSlice(ap.Object, "spec", "syncWindows"); found {
		t.Errorf("the vcluster project still carries %v once the hold is released, want no syncWindows key", windows)
	}

	t.Run("a refused read of the SLOPolicies fails the write", func(t *testing.T) {
		refused := errors.New("refused")
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*governancev1alpha1.SLOPolicyList); ok {
					return refused
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s}
		if err := r.ensureVClusterSyncProject(ctx, p, testVClusterCfg); !errors.Is(err, refused) || !strings.Contains(err.Error(), "ensure vcluster AppProject") {
			t.Errorf("ensureVClusterSyncProject: %v, want the refused read, wrapped as the project's", err)
		}
	})

	t.Run("the uninstall's write reads no SLOPolicy and keeps the windows", func(t *testing.T) {
		refuse := false
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p, sloPolicyWithHold("acme-slo", p.Name, true)).
			WithStatusSubresource(&governancev1alpha1.SLOPolicy{}).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*governancev1alpha1.SLOPolicyList); ok && refuse {
					return errors.New("refused")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s}
		if err := r.ensureVClusterSyncProject(ctx, p, testVClusterCfg); err != nil {
			t.Fatalf("ensureVClusterSyncProject: %v", err)
		}
		held := readSyncWindows(t, r, vclusterProjectName(p))
		refuse = true
		if err := r.ensureVClusterSyncProjectForUninstall(ctx, p, testVClusterCfg); err != nil {
			t.Fatalf("the uninstall's project write with the SLOPolicies unreadable: %v, want it to read none", err)
		}
		if got := readSyncWindows(t, r, vclusterProjectName(p)); len(held) != 1 || !reflect.DeepEqual(got, held) {
			t.Errorf("the vcluster project's windows after the uninstall's write are %v, want the ones it held, %v", got, held)
		}
	})
}

// TestObserveHoldReadsEveryProject: the Platform reconciler renders the hold
// onto the Platform's project and, on the vcluster tier, the vcluster
// Application's, each in a write of its own, so the SLO reconciler confirms it
// on every one of the two that exists.
func TestObserveHoldReadsEveryProject(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	sp := sloPolicyWithHold("acme-slo", p.Name, true)
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p, sp).
		WithStatusSubresource(&governancev1alpha1.SLOPolicy{}).Build()
	pr := &PlatformReconciler{Client: cl, Scheme: s}
	sr := &SLOReconciler{Client: cl}
	observe := func(want holdObservation, when string) {
		t.Helper()
		if got, err := sr.observeHold(ctx, p); err != nil || got != want {
			t.Errorf("observeHold %s: %+v, %v; want %+v", when, got, err, want)
		}
	}
	observe(holdObservation{unverifiable: true}, "with no project written")
	if err := pr.ensureAppProject(ctx, p); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}
	observe(holdObservation{present: true}, "with the Platform's project alone")
	if err := pr.ensureVClusterSyncProject(ctx, p, testVClusterCfg); err != nil {
		t.Fatalf("ensureVClusterSyncProject: %v", err)
	}
	observe(holdObservation{present: true}, "with both projects holding")
	ap := getVClusterProject(ctx, t, cl, p)
	unstructured.RemoveNestedField(ap.Object, "spec", "syncWindows")
	if err := cl.Update(ctx, ap); err != nil {
		t.Fatalf("take the window off the vcluster project: %v", err)
	}
	observe(holdObservation{}, "with the vcluster project's write missing the window")

	t.Run("a refused read of the vcluster project is an error", func(t *testing.T) {
		refused := errors.New("refused")
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p, sp).
			WithStatusSubresource(&governancev1alpha1.SLOPolicy{}).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == vclusterProjectName(p) {
					return refused
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		if err := (&PlatformReconciler{Client: cl, Scheme: s}).ensureAppProject(ctx, p); err != nil {
			t.Fatalf("ensureAppProject: %v", err)
		}
		if _, err := (&SLOReconciler{Client: cl}).observeHold(ctx, p); !errors.Is(err, refused) {
			t.Errorf("observeHold: %v, want the refused read", err)
		}
	})
}

// TestVClusterSyncProjectRepairsItsBinding: a sync that widens the vcluster
// Application's binding finds it put back on the next pass, with the
// SyncBindingRewritten Warning event the Platform's own binding raises.
func TestVClusterSyncProjectRepairsItsBinding(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	ns := PlatformNamespace(p)
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: vclusterSyncServiceAccount, Namespace: ns}
	widened := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: vclusterSyncServiceAccount, Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: vclusterSyncClusterRole},
		Subjects:   []rbacv1.Subject{subject, {Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:authenticated"}},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(widened).Build()
	rec := events.NewFakeRecorder(8)
	r := &PlatformReconciler{Client: cl, Scheme: s, Recorder: rec}
	for range 2 {
		if err := r.ensureVClusterSyncProject(ctx, p, testVClusterCfg); err != nil {
			t.Fatalf("ensureVClusterSyncProject: %v", err)
		}
	}
	rb := &rbacv1.RoleBinding{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(widened), rb); err != nil {
		t.Fatalf("get the vcluster Application's sync RoleBinding: %v", err)
	}
	if len(rb.Subjects) != 1 || rb.Subjects[0] != subject {
		t.Errorf("the vcluster Application's sync RoleBinding's subjects are %+v, want %+v alone", rb.Subjects, subject)
	}
	if len(rec.Events) != 1 {
		t.Fatalf("%d events over two passes, want 1: one for the binding written again", len(rec.Events))
	}
	if ev := <-rec.Events; !strings.Contains(ev, "Warning SyncBindingRewritten") || !strings.Contains(ev, vclusterSyncServiceAccount) {
		t.Errorf("event %q, want a SyncBindingRewritten Warning naming %s", ev, vclusterSyncServiceAccount)
	}
}

// TestVClusterApplicationSyncsThroughItsOwnProject: the vcluster Application
// names its own project, so the syncer's grants never reach the Platform's.
func TestVClusterApplicationSyncsThroughItsOwnProject(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s}
	p := syncIdentityPlatform(isolationVCluster)
	if err := r.ensureVClusterApplication(ctx, p, testVClusterCfg); err != nil {
		t.Fatalf("ensureVClusterApplication: %v", err)
	}
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(argoApplicationGVK)
	if err := cl.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: vclusterAppName(p)}, app); err != nil {
		t.Fatalf("get the vcluster Application: %v", err)
	}
	if got, _, _ := unstructured.NestedString(app.Object, "spec", "project"); got != vclusterProjectName(p) {
		t.Errorf("the vcluster Application syncs through project %q, want its own, %q", got, vclusterProjectName(p))
	}
}

// TestVClusterSyncProjectReportsARefusedWrite: a write the API server refuses
// fails the step, naming what it was writing, and Argo CD's absence reads as
// the vcluster tier's hard prerequisite, not as a passing step.
func TestVClusterSyncProjectReportsARefusedWrite(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("refused")
	s := vclusterProjectScheme(t)
	refuse := func(match func(client.Object) bool) interceptor.Funcs {
		return interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if match(obj) {
				return refused
			}
			return c.Create(ctx, obj, opts...)
		}}
	}
	for _, tc := range []struct {
		name  string
		funcs interceptor.Funcs
		want  string
	}{
		{"ServiceAccount", refuse(func(o client.Object) bool { _, ok := o.(*corev1.ServiceAccount); return ok }), "ensure vcluster sync ServiceAccount"},
		{"RoleBinding", refuse(func(o client.Object) bool { _, ok := o.(*rbacv1.RoleBinding); return ok }), "ensure vcluster sync RoleBinding"},
		{"AppProject", refuse(func(o client.Object) bool { _, ok := o.(*unstructured.Unstructured); return ok }), "ensure vcluster AppProject"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(tc.funcs).Build()
			r := &PlatformReconciler{Client: cl, Scheme: s}
			err := r.ensureVClusterSyncProject(ctx, syncIdentityPlatform(isolationVCluster), testVClusterCfg)
			if !errors.Is(err, refused) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want the refusal wrapped with %q", err, tc.want)
			}
		})
	}

	t.Run("the reconcile reports either", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(refuse(func(o client.Object) bool {
			_, ok := o.(*corev1.ServiceAccount)
			return ok
		})).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg, VCluster: &fakeVClusterFactoryUnit{}}
		if _, err := r.reconcileVClusterTier(ctx, syncIdentityPlatform(isolationVCluster)); !errors.Is(err, refused) {
			t.Errorf("reconcileVClusterTier: %v, want the refused ServiceAccount", err)
		}

		r = &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(noArgoCD).Build(), Scheme: s,
			VClusterCfg: testVClusterCfg, VCluster: &fakeVClusterFactoryUnit{}}
		if _, err := r.reconcileVClusterTier(ctx, syncIdentityPlatform(isolationVCluster)); !errors.Is(err, errArgoCDRequired) {
			t.Errorf("reconcileVClusterTier without Argo CD's kinds: %v, want errArgoCDRequired", err)
		}
	})
}

// TestVClusterTeardownKeepsTheProjectUntilArgoCDHasUninstalled: the vcluster
// Application carries Argo CD's resources finalizer, so deleting it uninstalls
// the release. Argo CD uninstalls it through the Application's project, so the
// teardown holds while the Application is finalizing, keeps the project, and
// deletes the project only once the Application is gone.
func TestVClusterTeardownKeepsTheProjectUntilArgoCDHasUninstalled(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s}
	p := syncIdentityPlatform(isolationVCluster)
	if err := r.ensureVClusterSyncProject(ctx, p, testVClusterCfg); err != nil {
		t.Fatalf("ensureVClusterSyncProject: %v", err)
	}
	if err := r.ensureVClusterApplication(ctx, p, testVClusterCfg); err != nil {
		t.Fatalf("ensureVClusterApplication: %v", err)
	}
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(argoApplicationGVK)
	appKey := client.ObjectKey{Namespace: argoCDNamespace, Name: vclusterAppName(p)}
	if err := cl.Get(ctx, appKey, app); err != nil {
		t.Fatalf("get the vcluster Application: %v", err)
	}
	if !controllerutil.ContainsFinalizer(app, argoCDResourcesFinalizer) {
		t.Fatalf("the vcluster Application's finalizers are %v, want %s: without it, deleting the Application leaves the release running",
			app.GetFinalizers(), argoCDResourcesFinalizer)
	}

	for range 2 {
		if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
			t.Fatalf("cleanupVClusterResources while Argo CD uninstalls the release: %v, want the teardown held", err)
		}
	}
	if err := cl.Get(ctx, appKey, app); err != nil || app.GetDeletionTimestamp() == nil {
		t.Fatalf("the vcluster Application should be deleting, held by Argo CD's finalizer: %v, deletionTimestamp %v", err, app.GetDeletionTimestamp())
	}
	getVClusterProject(ctx, t, cl, p)

	// Argo CD has uninstalled the release and drops its finalizer.
	controllerutil.RemoveFinalizer(app, argoCDResourcesFinalizer)
	if err := cl.Update(ctx, app); err != nil {
		t.Fatalf("drop the finalizer as Argo CD does: %v", err)
	}
	if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err != nil {
		t.Fatalf("cleanupVClusterResources once the Application is gone: %v", err)
	}
	gone := &unstructured.Unstructured{}
	gone.SetGroupVersionKind(appProjectGVK)
	if err := cl.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: vclusterProjectName(p)}, gone); !apierrors.IsNotFound(err) {
		t.Errorf("the vcluster project is still there once the Application is gone: %v", err)
	}

	// refusingReads refuses every read of the vcluster Application once
	// afterDelete is false, or only after the teardown has deleted it.
	refusingReads := func(t *testing.T, refused error, afterDelete bool) client.Client {
		t.Helper()
		project := &unstructured.Unstructured{}
		project.SetGroupVersionKind(appProjectGVK)
		project.SetName(vclusterProjectName(p))
		project.SetNamespace(argoCDNamespace)
		project.SetLabels(map[string]string{LabelPlatform: p.Name})
		deleted := false
		return fake.NewClientBuilder().WithScheme(s).WithObjects(project).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == argoApplicationGVK && (deleted || !afterDelete) {
					return refused
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == argoApplicationGVK {
					deleted = true
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	}
	for _, tc := range []struct {
		name, want  string
		afterDelete bool
	}{
		{"a refused read of the Application before its uninstall holds the teardown", "before its uninstall", false},
		{"a refused read of the Application at the gate holds the teardown", "teardown gate", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := errors.New("refused")
			cl := refusingReads(t, refused, tc.afterDelete)
			r := &PlatformReconciler{Client: cl, Scheme: s}
			if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); !errors.Is(err, refused) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("cleanupVClusterResources: %v, want the refused read, named %q", err, tc.want)
			}
			getVClusterProject(ctx, t, cl, p)
		})
	}

	t.Run("no Argo CD reads as gone", func(t *testing.T) {
		r := &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(noArgoCD).Build(), Scheme: s}
		if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err != nil {
			t.Errorf("cleanupVClusterResources with no Argo CD: %v, want nil", err)
		}
	})
}

// TestVClusterTeardownWritesTheIdentityBeforeDeletingTheApplication: Argo CD
// uninstalls the release as the vcluster project's identity once sync
// impersonation is on, so a binding removed before teardown is written again
// before the Application is deleted. A tenant namespace that is gone or
// terminating takes the release with it, so the refusal to write there does
// not hold the teardown; any other refusal does, before the Application goes.
func TestVClusterTeardownWritesTheIdentityBeforeDeletingTheApplication(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	ns := PlatformNamespace(p)
	bindingKey := client.ObjectKey{Namespace: ns, Name: vclusterSyncServiceAccount}
	appKey := client.ObjectKey{Namespace: argoCDNamespace, Name: vclusterAppName(p)}
	saNamed := func(obj client.Object) bool {
		sa, ok := obj.(*corev1.ServiceAccount)
		return ok && sa.Name == vclusterSyncServiceAccount
	}
	// installed writes the vcluster tier's project, identity and Application, then
	// removes the identity's binding, as a sync or a hand might have.
	installed := func(t *testing.T, funcs interceptor.Funcs) (client.Client, *PlatformReconciler) {
		t.Helper()
		cl := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(funcs).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s}
		if err := r.ensureVClusterSyncProject(ctx, p, testVClusterCfg); err != nil {
			t.Fatalf("ensureVClusterSyncProject: %v", err)
		}
		if err := r.ensureVClusterApplication(ctx, p, testVClusterCfg); err != nil {
			t.Fatalf("ensureVClusterApplication: %v", err)
		}
		if err := cl.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: bindingKey.Name, Namespace: ns}}); err != nil {
			t.Fatalf("remove the identity's binding: %v", err)
		}
		if err := cl.Delete(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: bindingKey.Name, Namespace: ns}}); err != nil {
			t.Fatalf("remove the identity's ServiceAccount: %v", err)
		}
		return cl, r
	}
	applicationDeleting := func(t *testing.T, cl client.Client) bool {
		t.Helper()
		app := &unstructured.Unstructured{}
		app.SetGroupVersionKind(argoApplicationGVK)
		if err := cl.Get(ctx, appKey, app); err != nil {
			t.Fatalf("get the vcluster Application: %v", err)
		}
		return app.GetDeletionTimestamp() != nil
	}

	t.Run("a removed binding is written again before the Application is deleted", func(t *testing.T) {
		boundAtDelete := errors.New("the Application was never deleted")
		cl, r := installed(t, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == argoApplicationGVK {
					boundAtDelete = c.Get(ctx, bindingKey, &rbacv1.RoleBinding{})
				}
				return c.Delete(ctx, obj, opts...)
			},
		})
		if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
			t.Fatalf("cleanupVClusterResources: %v, want the teardown held while Argo CD uninstalls", err)
		}
		if boundAtDelete != nil {
			t.Errorf("the identity's binding when the Application was deleted: %v, want it written again first", boundAtDelete)
		}
		rb := &rbacv1.RoleBinding{}
		if err := cl.Get(ctx, bindingKey, rb); err != nil || rb.RoleRef.Name != vclusterSyncClusterRole {
			t.Errorf("the identity's binding after the pass: %v, roleRef %+v, want it bound to %s", err, rb.RoleRef, vclusterSyncClusterRole)
		}
	})

	terminating := &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure, Code: 403, Reason: metav1.StatusReasonForbidden,
		Message: "serviceaccounts \"" + vclusterSyncServiceAccount + "\" is forbidden: unable to create new content in namespace " + ns + " because it is being terminated",
		Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{
			Type: corev1.NamespaceTerminatingCause, Message: "namespace " + ns + " is being terminated", Field: "metadata.namespace",
		}}},
	}}
	for _, tc := range []struct {
		name string
		err  error
		held bool
	}{
		{"a namespace already gone does not hold the teardown", apierrors.NewNotFound(corev1.Resource("namespaces"), ns), false},
		{"a terminating namespace does not hold the teardown", terminating, false},
		{"any other refusal holds it before the Application goes", errors.New("refused"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refuse := false
			cl, r := installed(t, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if refuse && saNamed(obj) {
						return tc.err
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			refuse = true
			err := r.cleanupVClusterResources(ctx, p, IAMConfig{})
			if tc.held {
				if !errors.Is(err, tc.err) || applicationDeleting(t, cl) {
					t.Errorf("cleanupVClusterResources: %v, Application deleting %v; want the refusal, before the Application is deleted",
						err, applicationDeleting(t, cl))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") || !applicationDeleting(t, cl) {
				t.Errorf("cleanupVClusterResources: %v, Application deleting %v; want the Application deleted and the teardown held on it",
					err, applicationDeleting(t, cl))
			}
		})
	}
}

// TestVClusterTeardownReadiesAnEarlierApplication: an earlier operator wrote the
// vcluster Application in the Platform's project, with no resources finalizer.
// Deleting it as it stands would leave the release running, and Argo CD
// uninstalls only what the Application's project permits. So teardown writes
// the vcluster project and its identity, gives the Application the finalizer
// and that project, then deletes it and waits for Argo CD. An Application
// already being deleted is left as it is, and a refused or lost write is
// reported or tolerated as it should be.
func TestVClusterTeardownReadiesAnEarlierApplication(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	appKey := client.ObjectKey{Namespace: argoCDNamespace, Name: vclusterAppName(p)}
	// earlier is the vcluster Application as operator 0.8.1 writes it.
	earlier := func(finalizers ...string) *unstructured.Unstructured {
		app := &unstructured.Unstructured{}
		app.SetGroupVersionKind(argoApplicationGVK)
		app.SetName(appKey.Name)
		app.SetNamespace(appKey.Namespace)
		app.SetLabels(map[string]string{LabelPlatform: p.Name})
		app.SetFinalizers(finalizers)
		_ = unstructured.SetNestedField(app.Object, p.Name, "spec", "project")
		_ = unstructured.SetNestedField(app.Object, PlatformNamespace(p), "spec", "destination", "namespace")
		return app
	}
	read := func(t *testing.T, cl client.Client) *unstructured.Unstructured {
		t.Helper()
		app := &unstructured.Unstructured{}
		app.SetGroupVersionKind(argoApplicationGVK)
		if err := cl.Get(ctx, appKey, app); err != nil {
			t.Fatalf("get the vcluster Application: %v", err)
		}
		return app
	}

	t.Run("an Application with no finalizer gets it and its own project, then is held", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(earlier()).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
		if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
			t.Fatalf("cleanupVClusterResources: %v, want the teardown held while Argo CD uninstalls", err)
		}
		app := read(t, cl)
		if !controllerutil.ContainsFinalizer(app, argoCDResourcesFinalizer) || app.GetDeletionTimestamp() == nil {
			t.Errorf("the Application's finalizers are %v, deleting %v; want %s, and the delete held on it",
				app.GetFinalizers(), app.GetDeletionTimestamp() != nil, argoCDResourcesFinalizer)
		}
		if project, _, _ := unstructured.NestedString(app.Object, "spec", "project"); project != vclusterProjectName(p) {
			t.Errorf("the Application uninstalls through project %q, want its own, %q", project, vclusterProjectName(p))
		}
		getVClusterProject(ctx, t, cl, p)
		if err := cl.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace(p), Name: vclusterSyncServiceAccount}, &rbacv1.RoleBinding{}); err != nil {
			t.Errorf("the vcluster Application's binding: %v, want it written before the uninstall", err)
		}
	})

	t.Run("the teardown reads no SLOPolicy", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(earlier()).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*governancev1alpha1.SLOPolicyList); ok {
					return errors.New("refused")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
		if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
			t.Fatalf("cleanupVClusterResources with the SLOPolicies unreadable: %v, want the teardown past its project write and held on Argo CD", err)
		}
		if app := read(t, cl); !controllerutil.ContainsFinalizer(app, argoCDResourcesFinalizer) || app.GetDeletionTimestamp() == nil {
			t.Errorf("the Application's finalizers are %v, deleting %v; want %s, and the delete held on it",
				app.GetFinalizers(), app.GetDeletionTimestamp() != nil, argoCDResourcesFinalizer)
		}
	})

	t.Run("an Application already being deleted is left as it is", func(t *testing.T) {
		held := earlier("tenant.example/hold")
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(held).Build()
		if err := cl.Delete(ctx, held); err != nil {
			t.Fatalf("start the Application's delete: %v", err)
		}
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
		if err := r.prepareVClusterUninstall(ctx, p); err != nil {
			t.Fatalf("prepareVClusterUninstall: %v", err)
		}
		app := read(t, cl)
		if project, _, _ := unstructured.NestedString(app.Object, "spec", "project"); project != p.Name || controllerutil.ContainsFinalizer(app, argoCDResourcesFinalizer) {
			t.Errorf("the deleting Application was changed: project %q, finalizers %v", project, app.GetFinalizers())
		}
	})

	t.Run("an Application with no spec gets one naming its project", func(t *testing.T) {
		bare := earlier()
		delete(bare.Object, "spec")
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(bare).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
		if err := r.prepareVClusterUninstall(ctx, p); err != nil {
			t.Fatalf("prepareVClusterUninstall: %v", err)
		}
		if project, _, _ := unstructured.NestedString(read(t, cl).Object, "spec", "project"); project != vclusterProjectName(p) {
			t.Errorf("the Application uninstalls through project %q, want %q", project, vclusterProjectName(p))
		}
	})

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"a refused write holds the teardown", errors.New("refused"), "finalizer and project"},
		{"an Application gone before the write needs none", apierrors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "applications"}, appKey.Name), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(earlier()).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == argoApplicationGVK {
						return tc.err
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
			err := r.prepareVClusterUninstall(ctx, p)
			if tc.want == "" && err != nil {
				t.Errorf("prepareVClusterUninstall: %v, want nil", err)
			}
			if tc.want != "" && (!errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("prepareVClusterUninstall: %v, want the refusal, named %q", err, tc.want)
			}
		})
	}
}

// TestVClusterTeardownClosesTheTenantProjectFirst: a deleted Platform's project
// admits no cluster-scoped kind from its first teardown pass on, before a tenant
// Application is deleted and runs its hooks, whatever Argo CD's impersonation
// switch says and however long the teardown is held. The rest of the project
// stays, and the Platform's stored condition says why its list is empty.
func TestVClusterTeardownClosesTheTenantProjectFirst(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	projectKey := client.ObjectKey{Namespace: argoCDNamespace, Name: ctrlTestPlatform}
	read := func(t *testing.T, cl client.Client) *unstructured.Unstructured {
		t.Helper()
		ap := &unstructured.Unstructured{}
		ap.SetGroupVersionKind(appProjectGVK)
		if err := cl.Get(ctx, projectKey, ap); err != nil {
			t.Fatalf("get the Platform's project: %v", err)
		}
		return ap
	}
	isProject := func(obj client.Object) bool {
		u, ok := obj.(*unstructured.Unstructured)
		return ok && u.GroupVersionKind() == appProjectGVK && u.GetName() == projectKey.Name
	}
	// open is a cluster where the Platform's project admits every kind, holding a
	// tenant Application and the vcluster's own, whose finalizer holds the teardown.
	open := func(t *testing.T, funcs interceptor.Funcs) (*PlatformReconciler, *platformv1alpha1.Platform) {
		t.Helper()
		p := syncIdentityPlatform(isolationVCluster)
		tenantApp := argoCDApplication(argoCDNamespace, "tenant-app", p.Name, map[string]interface{}{"server": vclusterInClusterServer(p), "namespace": "x"})
		tenantApp.SetLabels(map[string]string{LabelPlatform: p.Name})
		cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p, argoCDSettings("true"), tenantApp).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
		if err := r.ensureAppProject(ctx, p); err != nil {
			t.Fatalf("ensureAppProject: %v", err)
		}
		if err := r.ensureVClusterApplication(ctx, p, r.VClusterCfg); err != nil {
			t.Fatalf("ensureVClusterApplication: %v", err)
		}
		if got := projectClusterScopedKinds(t, cl, p); !reflect.DeepEqual(got, everyClusterScopedKind()) {
			t.Fatalf("the project admits cluster-scoped kinds %v before the teardown, want every kind", got)
		}
		r.Client = interceptor.NewClient(cl, funcs)
		return r, p
	}

	t.Run("before a tenant Application is deleted", func(t *testing.T) {
		var admitted []interface{}
		deleted, statusWrites := false, 0
		r, p := open(t, interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if obj.GetName() == "tenant-app" {
					deleted = true
					admitted, _, _ = unstructured.NestedSlice(read(t, c).Object, "spec", "clusterResourceWhitelist")
				}
				return c.Delete(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				statusWrites++
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		})
		before := read(t, r.Client)
		for range 3 {
			if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
				t.Fatalf("cleanupVClusterResources: %v, want it held on Argo CD", err)
			}
		}
		if !deleted || len(admitted) != 0 {
			t.Errorf("the tenant Application was deleted %v, with its project admitting cluster-scoped kinds %v; want it deleted under a project admitting none", deleted, admitted)
		}
		after := read(t, r.Client)
		if kinds, found, err := unstructured.NestedSlice(after.Object, "spec", "clusterResourceWhitelist"); err != nil || !found || len(kinds) != 0 {
			t.Errorf("the project's clusterResourceWhitelist during the teardown is %v (found %v, %v), want an empty list", kinds, found, err)
		}
		unstructured.RemoveNestedField(before.Object, "spec", "clusterResourceWhitelist")
		unstructured.RemoveNestedField(after.Object, "spec", "clusterResourceWhitelist")
		if !reflect.DeepEqual(before.Object["spec"], after.Object["spec"]) {
			t.Errorf("closing the list left the project's spec %v, want the rest as it was, %v", after.Object["spec"], before.Object["spec"])
		}
		stored := &platformv1alpha1.Platform{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(p), stored); err != nil {
			t.Fatalf("get the Platform: %v", err)
		}
		checkAdmittedCondition(t, stored, metav1.ConditionFalse, "PlatformDeleted", "being deleted")
		if statusWrites != 1 {
			t.Errorf("three teardown passes wrote the Platform's status %d times, want once, when the condition changed", statusWrites)
		}
	})

	for name, change := range map[string]func(*testing.T, client.Client, *platformv1alpha1.Platform){
		"a Platform whose condition says nothing of it": func(_ *testing.T, _ client.Client, p *platformv1alpha1.Platform) {
			p.Status.Conditions = nil
		},
		"impersonation off": func(t *testing.T, cl client.Client, _ *platformv1alpha1.Platform) {
			t.Helper()
			if err := cl.Update(ctx, argoCDSettings("false")); err != nil {
				t.Fatalf("switch impersonation off: %v", err)
			}
		},
		"an Application naming the host": func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) {
			t.Helper()
			if err := cl.Create(ctx, argoCDApplication(argoCDNamespace, "stray", p.Name, map[string]interface{}{"server": hostClusterServer})); err != nil {
				t.Fatalf("write the stray Application: %v", err)
			}
		},
	} {
		t.Run("with "+name, func(t *testing.T) {
			r, p := open(t, interceptor.Funcs{})
			change(t, r.Client, p)
			if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
				t.Fatalf("cleanupVClusterResources: %v, want it held on Argo CD", err)
			}
			if got := projectClusterScopedKinds(t, r.Client, p); len(got) != 0 {
				t.Errorf("the project admits cluster-scoped kinds %v during the teardown, want none", got)
			}
			checkAdmittedCondition(t, p, metav1.ConditionFalse, "PlatformDeleted", "being deleted")
		})
	}

	t.Run("not a project another writer holds", func(t *testing.T) {
		r, p := open(t, interceptor.Funcs{})
		ap := read(t, r.Client)
		ap.SetLabels(map[string]string{LabelPlatform: "another"})
		if err := r.Update(ctx, ap); err != nil {
			t.Fatalf("hand the project to another writer: %v", err)
		}
		if err := r.closeTenantClusterScopedKinds(ctx, p); err != nil {
			t.Fatalf("closeTenantClusterScopedKinds: %v", err)
		}
		if got := projectClusterScopedKinds(t, r.Client, p); !reflect.DeepEqual(got, everyClusterScopedKind()) {
			t.Errorf("another writer's project was changed to admit %v", got)
		}
		checkAdmittedCondition(t, p, metav1.ConditionTrue, "Admitted")
	})

	t.Run("not a project rewritten since it was read", func(t *testing.T) {
		r, p := open(t, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				ap := read(t, c)
				ap.SetLabels(map[string]string{LabelPlatform: "another"})
				if err := c.Update(ctx, ap); err != nil {
					t.Fatalf("rewrite the project: %v", err)
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		if err := r.closeTenantClusterScopedKinds(ctx, p); !apierrors.IsConflict(err) {
			t.Errorf("closeTenantClusterScopedKinds over a rewritten project: %v, want a conflict", err)
		}
		if got := projectClusterScopedKinds(t, r.Client, p); !reflect.DeepEqual(got, everyClusterScopedKind()) {
			t.Errorf("the rewritten project was changed to admit %v", got)
		}
	})

	notFound := apierrors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "appprojects"}, projectKey.Name)
	for name, funcs := range map[string]interceptor.Funcs{
		"gone": {Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key == projectKey {
				return notFound
			}
			return c.Get(ctx, key, obj, opts...)
		}},
		"gone since it was read": {Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if isProject(obj) {
				return notFound
			}
			return c.Patch(ctx, obj, patch, opts...)
		}},
		"of a kind the cluster does not serve": noArgoCD,
	} {
		t.Run("a project "+name+" holds nothing up", func(t *testing.T) {
			r, p := open(t, funcs)
			if err := r.closeTenantClusterScopedKinds(ctx, p); err != nil {
				t.Errorf("closeTenantClusterScopedKinds: %v, want nil", err)
			}
		})
	}

	refused := errors.New("the API server refused it")
	for name, funcs := range map[string]interceptor.Funcs{
		"read": {Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key == projectKey {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		}},
		"write": {Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if isProject(obj) {
				return refused
			}
			return c.Patch(ctx, obj, patch, opts...)
		}},
	} {
		t.Run("a refused "+name+" holds the teardown before any delete", func(t *testing.T) {
			r, p := open(t, funcs)
			if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); !errors.Is(err, refused) {
				t.Errorf("cleanupVClusterResources: %v, want the refusal", err)
			}
			app := &unstructured.Unstructured{}
			app.SetGroupVersionKind(argoApplicationGVK)
			if err := r.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: "tenant-app"}, app); err != nil {
				t.Errorf("the tenant Application after a refused %s: %v, want it still there", name, err)
			}
		})
	}

	// Whoever opened it, no Platform being deleted needs it.
	t.Run("a list opened while the teardown waits is emptied by its next pass", func(t *testing.T) {
		r, p := open(t, interceptor.Funcs{})
		for range 2 {
			if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
				t.Fatalf("cleanupVClusterResources: %v, want it held on Argo CD", err)
			}
			if got := projectClusterScopedKinds(t, r.Client, p); len(got) != 0 {
				t.Errorf("the project admits cluster-scoped kinds %v during the teardown, want none", got)
			}
			ap := read(t, r.Client)
			if err := errors.Join(unstructured.SetNestedSlice(ap.Object, everyClusterScopedKind(), "spec", "clusterResourceWhitelist"), r.Update(ctx, ap)); err != nil {
				t.Fatalf("open the list: %v", err)
			}
		}
	})

	// The list is empty by the time the condition is written, and the steps after it
	// take back what the tenant holds in AWS.
	t.Run("a refused status write holds nothing up", func(t *testing.T) {
		refusals := 0
		r, p := open(t, interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			refusals++
			return refused
		}})
		if err := r.cleanupVClusterResources(ctx, p, IAMConfig{}); err == nil || !strings.Contains(err.Error(), "Argo CD is still uninstalling") {
			t.Errorf("cleanupVClusterResources: %v, want it to get as far as Argo CD's uninstall", err)
		}
		if refusals != 1 {
			t.Errorf("the status was written %d times, want once", refusals)
		}
		if got := projectClusterScopedKinds(t, r.Client, p); len(got) != 0 {
			t.Errorf("the project admits cluster-scoped kinds %v during the teardown, want none", got)
		}
		app := &unstructured.Unstructured{}
		app.SetGroupVersionKind(argoApplicationGVK)
		if err := r.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: "tenant-app"}, app); !apierrors.IsNotFound(err) {
			t.Errorf("the tenant Application: %v, want it deleted", err)
		}
	})
}

// TestDeleteVClusterProject: the teardown removes the vcluster Application's
// project, and tolerates its absence and Argo CD's.
func TestDeleteVClusterProject(t *testing.T) {
	ctx := context.Background()
	s := vclusterProjectScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	project := &unstructured.Unstructured{}
	project.SetGroupVersionKind(appProjectGVK)
	project.SetName(vclusterProjectName(p))
	project.SetNamespace(argoCDNamespace)
	project.SetLabels(map[string]string{LabelPlatform: p.Name})

	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(project).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s}
	for range 2 {
		if err := r.deleteVClusterProject(ctx, p); err != nil {
			t.Fatalf("deleteVClusterProject: %v", err)
		}
	}
	gone := &unstructured.Unstructured{}
	gone.SetGroupVersionKind(appProjectGVK)
	if err := cl.Get(ctx, client.ObjectKeyFromObject(project), gone); !apierrors.IsNotFound(err) {
		t.Errorf("the vcluster project is still there after the teardown: %v", err)
	}

	r = &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(noArgoCD).Build(), Scheme: s}
	if err := r.deleteVClusterProject(ctx, p); err != nil {
		t.Errorf("deleteVClusterProject with no Argo CD: %v, want nil", err)
	}

	refused := errors.New("refused")
	r = &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(project.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return refused },
	}).Build(), Scheme: s}
	if err := r.deleteVClusterProject(ctx, p); !errors.Is(err, refused) || !strings.Contains(err.Error(), "delete vcluster AppProject") {
		t.Errorf("deleteVClusterProject: %v, want the refusal wrapped with %q", err, "delete vcluster AppProject")
	}
}
