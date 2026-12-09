/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// syncIdentityScheme serves the sync identity's kinds, the Platform, the
// SLOPolicies the AppProject's hold windows are read from, and the AppProject,
// which the operator reads as unstructured.
func syncIdentityScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := platformv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add platform scheme: %v", err)
	}
	if err := governancev1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add governance scheme: %v", err)
	}
	s.AddKnownTypeWithName(appProjectGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(appProjectGVK.GroupVersion().WithKind("AppProjectList"), &unstructured.UnstructuredList{})
	return s
}

func syncIdentityPlatform(isolation string) *platformv1alpha1.Platform {
	return &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: ctrlTestPlatform, Namespace: "tenants-acme"},
		Spec:       platformv1alpha1.PlatformSpec{Tenant: ctrlTestPlatform, Isolation: isolation},
	}
}

// argoCDSyncServiceAccount names the ServiceAccount Argo CD syncs to a
// destination as under impersonation, choosing as Argo CD does: the first of a
// project's destinationServiceAccounts whose server and namespace each match as
// a glob, its namespace the destination's unless the account names one. It
// reports false when none matches, which fails the sync.
func argoCDSyncServiceAccount(accounts []interface{}, server, namespace string) (string, string, bool) {
	for _, raw := range accounts {
		a, _ := raw.(map[string]interface{})
		s, _ := a["server"].(string)
		n, _ := a["namespace"].(string)
		sa, _ := a["defaultServiceAccount"].(string)
		serverMatches, _ := path.Match(s, server)
		namespaceMatches, _ := path.Match(n, namespace)
		if !serverMatches || !namespaceMatches {
			continue
		}
		if ns, name, qualified := strings.Cut(sa, ":"); qualified {
			return ns, name, true
		}
		return namespace, sa, true
	}
	return "", "", false
}

// TestEveryPlatformProjectNamesASyncServiceAccount: once Argo CD's sync
// impersonation is on, a sync to a destination its project names no
// ServiceAccount for fails. So on either tier, every destination a Platform's
// AppProject allows matches an entry, as Argo CD matches, and the entry names a
// ServiceAccount the operator writes in the API that destination serves.
// Turning the switch on cannot strand a tenant.
func TestEveryPlatformProjectNamesASyncServiceAccount(t *testing.T) {
	for _, isolation := range []string{"namespace", isolationVCluster} {
		t.Run(isolation, func(t *testing.T) {
			ctx := context.Background()
			s := syncIdentityScheme(t)
			p := syncIdentityPlatform(isolation)
			host := fake.NewClientBuilder().WithScheme(s).Build()
			vc := fake.NewClientBuilder().WithScheme(s).Build()
			r := &PlatformReconciler{Client: host, Scheme: s,
				VClusterCfg: VClusterConfig{ChartRepoURL: "https://charts.loft.sh", ChartVersion: "0.36.1"}}

			if err := r.ensureTenantSyncIdentity(ctx, p); err != nil {
				t.Fatalf("ensureTenantSyncIdentity: %v", err)
			}
			if isolation == isolationVCluster {
				if err := r.ensureVClusterSyncIdentity(ctx, vc, p); err != nil {
					t.Fatalf("ensureVClusterSyncIdentity: %v", err)
				}
			}
			if err := r.ensureAppProject(ctx, p); err != nil {
				t.Fatalf("ensureAppProject: %v", err)
			}
			ap := &unstructured.Unstructured{}
			ap.SetGroupVersionKind(appProjectGVK)
			if err := host.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
				t.Fatalf("get AppProject: %v", err)
			}
			destinations, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinations")
			accounts, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinationServiceAccounts")
			if want := map[string]int{"namespace": 1, isolationVCluster: 2}[isolation]; len(destinations) != want {
				t.Fatalf("the %s tier's project allows %d destinations, want %d: %v", isolation, len(destinations), want, destinations)
			}
			for _, raw := range destinations {
				d, _ := raw.(map[string]interface{})
				server, _ := d["server"].(string)
				pattern, _ := d["namespace"].(string)
				namespaces := []string{pattern}
				if pattern == "*" {
					namespaces = []string{"default", PlatformNamespace(p), metav1.NamespaceSystem}
				}
				api := map[string]client.Client{hostClusterServer: host, vclusterInClusterServer(p): vc}[server]
				if api == nil {
					t.Fatalf("destination server %q is neither the host nor the Platform's vcluster", server)
				}
				for _, ns := range namespaces {
					saNamespace, saName, ok := argoCDSyncServiceAccount(accounts, server, ns)
					if !ok {
						t.Errorf("no destinationServiceAccounts entry matches %s %s: with impersonation on, its syncs fail", server, ns)
						continue
					}
					sa := &corev1.ServiceAccount{}
					if err := api.Get(ctx, client.ObjectKey{Namespace: saNamespace, Name: saName}, sa); err != nil {
						t.Errorf("%s %s syncs as %s/%s, which the operator did not write there: %v", server, ns, saNamespace, saName, err)
					}
				}
			}
		})
	}
}

// TestTenantSyncIdentityBindsItsTiersRole: the sync ServiceAccount is bound to
// what its tier's Applications may write, and a Platform moving between tiers
// has its binding replaced, since a RoleBinding's roleRef cannot change.
func TestTenantSyncIdentityBindsItsTiersRole(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	deletes := 0
	cl := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*rbacv1.RoleBinding); ok {
				deletes++
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s}
	p := syncIdentityPlatform("namespace")

	for _, step := range []struct {
		isolation   string
		wantRole    string
		wantDeletes int
	}{
		{"namespace", tenantSyncClusterRole, 0},
		{"namespace", tenantSyncClusterRole, 0},
		{isolationVCluster, tenantSyncVClusterClusterRole, 1},
		{"namespace", tenantSyncClusterRole, 2},
	} {
		p.Spec.Isolation = step.isolation
		if err := r.ensureTenantSyncIdentity(ctx, p); err != nil {
			t.Fatalf("%s: ensureTenantSyncIdentity: %v", step.isolation, err)
		}
		rb := &rbacv1.RoleBinding{}
		if err := cl.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace(p), Name: tenantSyncServiceAccount}, rb); err != nil {
			t.Fatalf("%s: get sync RoleBinding: %v", step.isolation, err)
		}
		wantRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: step.wantRole}
		if rb.RoleRef != wantRef {
			t.Errorf("%s: the sync RoleBinding binds %+v, want %+v", step.isolation, rb.RoleRef, wantRef)
		}
		wantSubject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: tenantSyncServiceAccount, Namespace: PlatformNamespace(p)}
		if len(rb.Subjects) != 1 || rb.Subjects[0] != wantSubject {
			t.Errorf("%s: the sync RoleBinding's subjects are %+v, want the sync ServiceAccount alone", step.isolation, rb.Subjects)
		}
		if deletes != step.wantDeletes {
			t.Errorf("%s: %d RoleBinding deletes so far, want %d: a changed tier replaces the binding, an unchanged one keeps it", step.isolation, deletes, step.wantDeletes)
		}
	}
}

// TestVClusterSyncIdentityHoldsTheVClustersAdmin: inside a vcluster, the sync
// ServiceAccount is bound to cluster-admin, what a sync into the vcluster holds
// through its kubeconfig today, so impersonation narrows nothing there.
func TestVClusterSyncIdentityHoldsTheVClustersAdmin(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	vc := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PlatformReconciler{Scheme: s}
	p := syncIdentityPlatform(isolationVCluster)
	for range 2 {
		if err := r.ensureVClusterSyncIdentity(ctx, vc, p); err != nil {
			t.Fatalf("ensureVClusterSyncIdentity: %v", err)
		}
	}
	crb := &rbacv1.ClusterRoleBinding{}
	if err := vc.Get(ctx, client.ObjectKey{Name: vclusterSyncBindingName}, crb); err != nil {
		t.Fatalf("get the vcluster's sync ClusterRoleBinding: %v", err)
	}
	if crb.RoleRef.Name != "cluster-admin" || crb.RoleRef.Kind != "ClusterRole" {
		t.Errorf("the vcluster's sync binding refers to %+v, want ClusterRole cluster-admin", crb.RoleRef)
	}
	want := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: tenantSyncServiceAccount, Namespace: metav1.NamespaceSystem}
	if len(crb.Subjects) != 1 || crb.Subjects[0] != want {
		t.Errorf("the vcluster's sync binding's subjects are %+v, want %+v alone", crb.Subjects, want)
	}
}

// TestSyncIdentityReportsARefusedWrite: a write or read the API server refuses
// fails the reconcile, naming what it was writing, rather than passing with the
// identity half written.
func TestSyncIdentityReportsARefusedWrite(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("refused")
	s := syncIdentityScheme(t)
	staleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: tenantSyncServiceAccount, Namespace: PlatformNamespace(syncIdentityPlatform(""))},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: tenantSyncClusterRole},
	}
	for _, tc := range []struct {
		name      string
		isolation string
		objects   []client.Object
		funcs     interceptor.Funcs
		vcluster  bool
		want      string
	}{
		{name: "ServiceAccount create", isolation: "namespace", want: "ensure sync ServiceAccount", funcs: interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ServiceAccount); ok {
					return refused
				}
				return c.Create(ctx, obj, opts...)
			}}},
		{name: "RoleBinding read", isolation: "namespace", want: "get sync RoleBinding", funcs: interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*rbacv1.RoleBinding); ok {
					return refused
				}
				return c.Get(ctx, key, obj, opts...)
			}}},
		{name: "stale RoleBinding delete", isolation: isolationVCluster, objects: []client.Object{staleBinding},
			want: "replace sync RoleBinding bound to " + tenantSyncClusterRole, funcs: interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					return refused
				}}},
		{name: "RoleBinding create", isolation: "namespace", want: "ensure sync RoleBinding", funcs: interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*rbacv1.RoleBinding); ok {
					return refused
				}
				return c.Create(ctx, obj, opts...)
			}}},
		{name: "vcluster ServiceAccount create", vcluster: true, want: "ensure vcluster-internal sync ServiceAccount", funcs: interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.ServiceAccount); ok {
					return refused
				}
				return c.Create(ctx, obj, opts...)
			}}},
		{name: "vcluster ClusterRoleBinding create", vcluster: true, want: "ensure vcluster-internal sync ClusterRoleBinding", funcs: interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*rbacv1.ClusterRoleBinding); ok {
					return refused
				}
				return c.Create(ctx, obj, opts...)
			}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.objects...).WithInterceptorFuncs(tc.funcs).Build()
			r := &PlatformReconciler{Client: cl, Scheme: s}
			var err error
			if tc.vcluster {
				err = r.ensureVClusterSyncIdentity(ctx, cl, syncIdentityPlatform(isolationVCluster))
			} else {
				err = r.ensureTenantSyncIdentity(ctx, syncIdentityPlatform(tc.isolation))
			}
			if !errors.Is(err, refused) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want the refusal wrapped with %q", err, tc.want)
			}
		})
	}
}
