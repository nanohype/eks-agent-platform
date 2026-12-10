/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"path"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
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
// ServiceAccount for fails. So on either tier, every destination of every
// project the operator writes for a Platform (its own, and on the vcluster tier
// the vcluster Application's) matches an entry, as Argo CD matches, and the
// entry names a ServiceAccount the operator writes in the API that destination
// serves. Turning the switch on cannot strand a tenant or its vcluster. On the
// vcluster tier the Platform's project reaches the vcluster alone, and nothing
// of the tenant's sync identity is written on the host.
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
			projects := map[string]int{p.Name: 1}
			if isolation == isolationVCluster {
				if err := r.ensureVClusterSyncProject(ctx, p, r.VClusterCfg); err != nil {
					t.Fatalf("ensureVClusterSyncProject: %v", err)
				}
				projects = map[string]int{p.Name: 1, vclusterProjectName(p): 1}
				ap := &unstructured.Unstructured{}
				ap.SetGroupVersionKind(appProjectGVK)
				if err := host.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
					t.Fatalf("get AppProject %s: %v", p.Name, err)
				}
				destinations, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinations")
				if want := []interface{}{map[string]interface{}{"server": vclusterInClusterServer(p), "namespace": "*"}}; !reflect.DeepEqual(destinations, want) {
					t.Errorf("the vcluster tier's Platform project allows %v, want its vcluster alone, %v", destinations, want)
				}
				key := client.ObjectKey{Namespace: PlatformNamespace(p), Name: tenantSyncServiceAccount}
				if err := host.Get(ctx, key, &corev1.ServiceAccount{}); !apierrors.IsNotFound(err) {
					t.Errorf("the host's %s ServiceAccount on the vcluster tier: %v, want none", tenantSyncServiceAccount, err)
				}
				if err := host.Get(ctx, key, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
					t.Errorf("the host's %s RoleBinding on the vcluster tier: %v, want none", tenantSyncServiceAccount, err)
				}
			}
			for name, want := range projects {
				ap := &unstructured.Unstructured{}
				ap.SetGroupVersionKind(appProjectGVK)
				if err := host.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: name}, ap); err != nil {
					t.Fatalf("get AppProject %s: %v", name, err)
				}
				destinations, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinations")
				accounts, _, _ := unstructured.NestedSlice(ap.Object, "spec", "destinationServiceAccounts")
				if len(destinations) != want {
					t.Fatalf("project %s allows %d destinations, want %d: %v", name, len(destinations), want, destinations)
				}
				namesAnAccount(ctx, t, p, destinations, accounts, map[string]client.Client{hostClusterServer: host, vclusterInClusterServer(p): vc})
			}
		})
	}
}

// namesAnAccount checks that each destination matches an entry of accounts, as
// Argo CD matches, naming a ServiceAccount that exists in the API serving it.
func namesAnAccount(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform, destinations, accounts []interface{}, apis map[string]client.Client) {
	t.Helper()
	for _, raw := range destinations {
		d, _ := raw.(map[string]interface{})
		server, _ := d["server"].(string)
		pattern, _ := d["namespace"].(string)
		namespaces := []string{pattern}
		if pattern == "*" {
			namespaces = []string{"default", PlatformNamespace(p), metav1.NamespaceSystem}
		}
		api := apis[server]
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
}

// TestTenantSyncIdentityRepairsItsBinding: the sync ServiceAccount is bound to
// what a tenant's Applications may write, on the namespace tier. A binding under the operator's name
// bound to anything else, a namespaced Role sharing the ClusterRole's name
// among them, is deleted and written again, finalizers and all, since a
// RoleBinding's roleRef cannot change and the tenant's own syncs can rewrite
// it; one already bound right is kept, its subjects put back to the sync
// ServiceAccount alone, whatever a sync added beside it. Every binding written
// again, and only those, raises one Warning event on the Platform; writing a
// binding that was missing raises none.
func TestTenantSyncIdentityRepairsItsBinding(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	ns := PlatformNamespace(syncIdentityPlatform(""))
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: tenantSyncServiceAccount, Namespace: ns}
	live := func(ref rbacv1.RoleRef, finalizers ...string) client.Object {
		return &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: tenantSyncServiceAccount, Namespace: ns, Finalizers: finalizers},
			RoleRef:    ref,
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: ns}},
		}
	}
	clusterRole := func(name string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
	}
	// widened is the binding bound right, with a subject a sync added beside
	// the sync ServiceAccount: RBAC grants a tenant's syncs RoleBindings whole.
	widened := func(added rbacv1.Subject) client.Object {
		rb := live(clusterRole(tenantSyncClusterRole)).(*rbacv1.RoleBinding)
		rb.Subjects = []rbacv1.Subject{subject, added}
		return rb
	}
	for _, tc := range []struct {
		name        string
		isolation   string
		live        []client.Object
		wantRole    string
		wantDeletes int
	}{
		{name: "none yet", isolation: "namespace", wantRole: tenantSyncClusterRole},
		{name: "bound right, wrong subjects", isolation: "namespace", live: []client.Object{live(clusterRole(tenantSyncClusterRole))},
			wantRole: tenantSyncClusterRole},
		{name: "bound right, system:authenticated added", isolation: "namespace",
			live:     []client.Object{widened(rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "system:authenticated"})},
			wantRole: tenantSyncClusterRole},
		{name: "bound right, another namespace's ServiceAccount added", isolation: "namespace",
			live:     []client.Object{widened(rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "default", Namespace: "elsewhere"})},
			wantRole: tenantSyncClusterRole},
		{name: "bound to the vcluster Application's role", isolation: "namespace", live: []client.Object{live(clusterRole(vclusterSyncClusterRole))},
			wantRole: tenantSyncClusterRole, wantDeletes: 1},
		{name: "bound to a namespaced Role of the same name", isolation: "namespace",
			live:     []client.Object{live(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: tenantSyncClusterRole})},
			wantRole: tenantSyncClusterRole, wantDeletes: 1},
		{name: "bound elsewhere and held by a finalizer", isolation: "namespace",
			live:     []client.Object{live(clusterRole("admin"), "tenant.example/hold")},
			wantRole: tenantSyncClusterRole, wantDeletes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deletes := 0
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.live...).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*rbacv1.RoleBinding); ok {
						deletes++
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			rec := events.NewFakeRecorder(8)
			r := &PlatformReconciler{Client: cl, Scheme: s, Recorder: rec}
			p := syncIdentityPlatform(tc.isolation)
			for range 2 {
				if err := r.ensureTenantSyncIdentity(ctx, p); err != nil {
					t.Fatalf("ensureTenantSyncIdentity: %v", err)
				}
			}
			wantEvents := 0
			if len(tc.live) > 0 {
				wantEvents = 1
			}
			if len(rec.Events) != wantEvents {
				t.Errorf("%d events over two passes, want %d: one for a binding written again, none otherwise", len(rec.Events), wantEvents)
			}
			for len(rec.Events) > 0 {
				if ev := <-rec.Events; !strings.Contains(ev, "Warning SyncBindingRewritten") {
					t.Errorf("event %q, want a SyncBindingRewritten Warning", ev)
				}
			}
			rb := &rbacv1.RoleBinding{}
			if err := cl.Get(ctx, client.ObjectKey{Namespace: ns, Name: tenantSyncServiceAccount}, rb); err != nil {
				t.Fatalf("get sync RoleBinding: %v", err)
			}
			if want := clusterRole(tc.wantRole); rb.RoleRef != want {
				t.Errorf("the sync RoleBinding binds %+v, want %+v", rb.RoleRef, want)
			}
			if len(rb.Subjects) != 1 || rb.Subjects[0] != subject {
				t.Errorf("the sync RoleBinding's subjects are %+v, want the sync ServiceAccount alone", rb.Subjects)
			}
			if len(rb.Finalizers) != 0 || rb.DeletionTimestamp != nil {
				t.Errorf("the sync RoleBinding is held for deletion (finalizers %v, deleted %v), want a live binding", rb.Finalizers, rb.DeletionTimestamp)
			}
			if deletes != tc.wantDeletes {
				t.Errorf("%d RoleBinding deletes over two passes, want %d: a binding bound elsewhere is replaced once, and one bound right is kept", deletes, tc.wantDeletes)
			}
		})
	}
}

// TestVClusterTierWritesNoHostSyncIdentity: on the vcluster tier a tenant's
// Applications sync into the vcluster alone, so the operator writes no sync
// ServiceAccount or binding in the host namespace, and leaves one it finds
// there as it is. A vcluster-tier Platform with no vcluster configured gets a
// project with no destination at all, rather than the host namespace.
func TestVClusterTierWritesNoHostSyncIdentity(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	key := client.ObjectKey{Namespace: PlatformNamespace(p), Name: tenantSyncServiceAccount}
	cl := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
	if err := r.ensureTenantSyncIdentity(ctx, p); err != nil {
		t.Fatalf("ensureTenantSyncIdentity: %v", err)
	}
	if err := cl.Get(ctx, key, &corev1.ServiceAccount{}); !apierrors.IsNotFound(err) {
		t.Errorf("the host's %s ServiceAccount: %v, want none", tenantSyncServiceAccount, err)
	}
	if err := cl.Get(ctx, key, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
		t.Errorf("the host's %s RoleBinding: %v, want none", tenantSyncServiceAccount, err)
	}

	t.Run("no vcluster configured, no destination", func(t *testing.T) {
		r := &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s}
		destinations, accounts := r.tenantDestinations(p)
		if len(destinations) != 0 || len(accounts) != 0 {
			t.Errorf("destinations %v and accounts %v with no vcluster configured, want none", destinations, accounts)
		}
	})
}

// TestTenantSyncIdentityReadsItsBindingPastTheCache: the binding is read
// through APIReader, so a replacement's write never finds the binding it has
// just deleted in a cache that has not caught up. The cached client here goes
// on serving the deleted binding.
func TestTenantSyncIdentityReadsItsBindingPastTheCache(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	ns := PlatformNamespace(syncIdentityPlatform(""))
	stale := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: tenantSyncServiceAccount, Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: tenantSyncClusterRole},
	}
	api := fake.NewClientBuilder().WithScheme(s).WithObjects(stale.DeepCopy()).Build()
	cached := interceptor.NewClient(api, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if rb, ok := obj.(*rbacv1.RoleBinding); ok {
				stale.DeepCopyInto(rb)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := &PlatformReconciler{Client: cached, APIReader: api, Scheme: s}
	if err := r.ensureTenantSyncIdentity(ctx, syncIdentityPlatform("namespace")); err != nil {
		t.Fatalf("ensureTenantSyncIdentity: %v", err)
	}
	rb := &rbacv1.RoleBinding{}
	if err := api.Get(ctx, client.ObjectKey{Namespace: ns, Name: tenantSyncServiceAccount}, rb); err != nil {
		t.Fatalf("get sync RoleBinding: %v", err)
	}
	if want := (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: tenantSyncClusterRole}); rb.RoleRef != want {
		t.Errorf("the sync RoleBinding binds %+v, want %+v", rb.RoleRef, want)
	}
}

// TestVClusterSyncIdentityHoldsTheVClustersAdmin: inside a vcluster, the sync
// ServiceAccount is bound to cluster-admin, the rights the vcluster's kubeconfig
// gives Argo CD there, so impersonation narrows nothing inside it. A binding the
// tenant, the vcluster's admin, rewrote is replaced.
func TestVClusterSyncIdentityHoldsTheVClustersAdmin(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	rewritten := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: vclusterSyncBindingName, Finalizers: []string{"tenant.example/hold"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
	}
	for _, tc := range []struct {
		name string
		live []client.Object
	}{
		{name: "none yet"},
		{name: "rewritten inside the vcluster to bind view", live: []client.Object{rewritten}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vc := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.live...).Build()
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
			if len(crb.Finalizers) != 0 || crb.DeletionTimestamp != nil {
				t.Errorf("the vcluster's sync binding is held for deletion (finalizers %v), want a live binding", crb.Finalizers)
			}
		})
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
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: vclusterSyncClusterRole},
	}
	heldBinding := staleBinding.DeepCopy()
	heldBinding.Finalizers = []string{"tenant.example/hold"}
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
		{name: "RoleBinding read", isolation: "namespace", want: "ensure sync RoleBinding: read it", funcs: interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*rbacv1.RoleBinding); ok {
					return refused
				}
				return c.Get(ctx, key, obj, opts...)
			}}},
		{name: "stale RoleBinding delete", isolation: "namespace", objects: []client.Object{staleBinding},
			want: "delete the one bound to ClusterRole " + vclusterSyncClusterRole, funcs: interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					return refused
				}}},
		{name: "held binding's finalizers", isolation: "namespace", objects: []client.Object{heldBinding},
			want: "clear the finalizers of the one bound to ClusterRole " + vclusterSyncClusterRole, funcs: interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*rbacv1.RoleBinding); ok {
						return refused
					}
					return c.Update(ctx, obj, opts...)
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
