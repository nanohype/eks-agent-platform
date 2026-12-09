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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
