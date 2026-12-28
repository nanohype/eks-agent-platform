/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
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
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// syncIdentityScheme serves the sync identity's kinds, the Platform, the
// SLOPolicies the AppProject's hold windows are read from, and the AppProject
// and Application, which the operator reads as unstructured.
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
	s.AddKnownTypeWithName(argoApplicationGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(argoApplicationListGVK, &unstructured.UnstructuredList{})
	return s
}

func syncIdentityPlatform(isolation string) *platformv1alpha1.Platform {
	return &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: ctrlTestPlatform, Namespace: "tenants-acme", Generation: 4},
		Spec:       platformv1alpha1.PlatformSpec{Tenant: ctrlTestPlatform, Isolation: isolation},
	}
}

// argoCDSettings is argocd-cm with the sync impersonation switch set to value.
func argoCDSettings(value string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: argoCDSettingsConfigMap, Namespace: argoCDNamespace},
		Data:       map[string]string{argoCDImpersonationKey: value},
	}
}

// everyClusterScopedKind is a project's list that admits all of them.
func everyClusterScopedKind() []interface{} {
	return []interface{}{map[string]interface{}{"group": "*", "kind": "*"}}
}

// projectClusterScopedKinds is the list of cluster-scoped kinds the project the
// operator wrote for p admits.
func projectClusterScopedKinds(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) []interface{} {
	t.Helper()
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := cl.Get(context.Background(), client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
		t.Fatalf("get AppProject: %v", err)
	}
	kinds, found, err := unstructured.NestedSlice(ap.Object, "spec", "clusterResourceWhitelist")
	if err != nil || !found {
		t.Fatalf("read the project's clusterResourceWhitelist: found %v, %v", found, err)
	}
	return kinds
}

// checkAdmittedCondition holds the Platform's ClusterScopedKindsAdmitted
// condition to status and reason, at the Platform's generation, and its message
// to every one of mentions.
func checkAdmittedCondition(t *testing.T, p *platformv1alpha1.Platform, status metav1.ConditionStatus, reason string, mentions ...string) {
	t.Helper()
	cond := apimeta.FindStatusCondition(p.Status.Conditions, conditionClusterScopedKindsAdmitted)
	if cond == nil {
		t.Fatalf("no %s condition, want %s (%s)", conditionClusterScopedKindsAdmitted, status, reason)
	}
	if cond.Status != status || cond.Reason != reason {
		t.Errorf("the %s condition is %s (%s), want %s (%s)", conditionClusterScopedKindsAdmitted, cond.Status, cond.Reason, status, reason)
	}
	if cond.ObservedGeneration != p.Generation {
		t.Errorf("the %s condition was observed at generation %d, want the Platform's, %d", conditionClusterScopedKindsAdmitted, cond.ObservedGeneration, p.Generation)
	}
	for _, m := range mentions {
		if !strings.Contains(cond.Message, m) {
			t.Errorf("the %s condition says %q, want it to name %q", conditionClusterScopedKindsAdmitted, cond.Message, m)
		}
	}
}

// argoCDSyncServiceAccount names the ServiceAccount Argo CD syncs to a
// destination as under impersonation, choosing as Argo CD does: the first of a
// project's destinationServiceAccounts whose server and namespace each match as
// a glob, its namespace the destination's unless the account names one. It
// reports false when none matches, which fails the sync. A glob's * matches a
// slash too, as Argo CD's does.
func argoCDSyncServiceAccount(accounts []interface{}, server, namespace string) (string, string, bool) {
	matches := func(glob, value string) bool {
		pattern := strings.ReplaceAll(regexp.QuoteMeta(glob), `\*`, `.*`)
		return regexp.MustCompile("^(?:" + pattern + ")$").MatchString(value)
	}
	for _, raw := range accounts {
		a, _ := raw.(map[string]interface{})
		s, _ := a["server"].(string)
		n, _ := a["namespace"].(string)
		sa, _ := a["defaultServiceAccount"].(string)
		if !matches(s, server) || !matches(n, namespace) {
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

// TestTenantProjectAdmitsClusterScopedKindsInItsVClusterAlone: a Platform's
// project admits every cluster-scoped kind only when its own vcluster is the one
// place it reaches. With any other destination in the list, the host beside the
// vcluster among them, it admits none, whatever the Platform's tier, since Argo
// CD would let a tenant Application write each admitted kind there. Argo CD's
// sync impersonation is on throughout.
func TestTenantProjectAdmitsClusterScopedKindsInItsVClusterAlone(t *testing.T) {
	p := syncIdentityPlatform(isolationVCluster)
	other := syncIdentityPlatform(isolationVCluster)
	other.Name = "another"
	if vclusterInClusterServer(p) == vclusterInClusterServer(other) {
		t.Fatalf("two Platforms' vclusters share the server %s", vclusterInClusterServer(p))
	}
	destination := func(key, value string) interface{} {
		return map[string]interface{}{key: value, "namespace": "*"}
	}
	own := destination("server", vclusterInClusterServer(p))
	every, none := everyClusterScopedKind(), []interface{}{}
	r := &PlatformReconciler{Client: fake.NewClientBuilder().WithScheme(syncIdentityScheme(t)).WithObjects(argoCDSettings("true")).Build()}
	for _, tc := range []struct {
		name         string
		destinations []interface{}
		want         []interface{}
	}{
		{"its own vcluster", []interface{}{own}, every},
		{"the host cluster", []interface{}{destination("server", hostClusterServer)}, none},
		{"its own vcluster, then the host cluster", []interface{}{own, destination("server", hostClusterServer)}, none},
		{"the host cluster, then its own vcluster", []interface{}{destination("server", hostClusterServer), own}, none},
		{"its own vcluster and another tenant's", []interface{}{own, destination("server", vclusterInClusterServer(other))}, none},
		{"its own vcluster and every server", []interface{}{own, destination("server", "*")}, none},
		{"its own vcluster and a cluster by name", []interface{}{own, destination("name", "in-cluster")}, none},
		{"no destination", none, none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.tenantClusterScopedKinds(context.Background(), p, tc.destinations)
			if err != nil {
				t.Fatalf("tenantClusterScopedKinds: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("a project reaching %v admits cluster-scoped kinds %v, want %v", tc.destinations, got, tc.want)
			}
		})
	}
}

// TestTenantProjectAdmitsClusterScopedKindsOnlyWhileArgoCDImpersonates: with
// impersonation off, Argo CD writes with its controller's own rights wherever an
// Application names, and a project's destinations do not stop a sync that is
// already running or a deletion. So the vcluster tier's project admits
// cluster-scoped kinds only while the switch reads "true", the one value Argo CD
// takes as on, and closes the list again at the first pass after it goes off. The
// Platform's condition says which. The namespace tier's project admits none
// whatever the switch says, and reports nothing.
func TestTenantProjectAdmitsClusterScopedKindsOnlyWhileArgoCDImpersonates(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p.DeepCopy()).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
	pass := func(p *platformv1alpha1.Platform) []interface{} {
		t.Helper()
		if err := r.ensureAppProject(ctx, p); err != nil {
			t.Fatalf("ensureAppProject: %v", err)
		}
		return projectClusterScopedKinds(t, cl, p)
	}

	if got := pass(p); len(got) != 0 {
		t.Errorf("with no %s, the project admits cluster-scoped kinds %v, want none", argoCDSettingsConfigMap, got)
	}
	checkAdmittedCondition(t, p, metav1.ConditionFalse, "SyncImpersonationOff", argoCDSettingsConfigMap, argoCDImpersonationKey)

	unset := argoCDSettings("")
	unset.Data = nil
	if err := cl.Create(ctx, unset); err != nil {
		t.Fatalf("create %s: %v", argoCDSettingsConfigMap, err)
	}
	if got := pass(p); len(got) != 0 {
		t.Errorf("with the switch unset, the project admits cluster-scoped kinds %v, want none", got)
	}
	// "true" comes before each value that closes the list again.
	for _, value := range []string{"", "true", "false", "true", "True", "true", "1", "true", " true"} {
		settings := argoCDSettings(value)
		if err := cl.Update(ctx, settings); err != nil {
			t.Fatalf("set the switch to %q: %v", value, err)
		}
		got := pass(p)
		if value == "true" {
			if !reflect.DeepEqual(got, everyClusterScopedKind()) {
				t.Errorf("with the switch %q, the project admits cluster-scoped kinds %v, want every kind", value, got)
			}
			checkAdmittedCondition(t, p, metav1.ConditionTrue, "Admitted")
			continue
		}
		if len(got) != 0 {
			t.Errorf("with the switch %q, the project admits cluster-scoped kinds %v, want none", value, got)
		}
		checkAdmittedCondition(t, p, metav1.ConditionFalse, "SyncImpersonationOff")
	}

	if err := cl.Update(ctx, argoCDSettings("true")); err != nil {
		t.Fatalf("switch impersonation on: %v", err)
	}
	onHost := syncIdentityPlatform("namespace")
	onHost.Name = "on-the-host"
	if got := pass(onHost); len(got) != 0 {
		t.Errorf("the namespace tier's project admits cluster-scoped kinds %v with impersonation on, want none", got)
	}
	if len(onHost.Status.Conditions) != 0 {
		t.Errorf("the namespace tier's Platform reports %v, want no condition from its project", onHost.Status.Conditions)
	}
}

// TestTenantProjectReadsTheImpersonationSwitchPastTheCache: a cache that still
// holds the switch on after it went off would keep the list open with nothing
// behind it.
func TestTenantProjectReadsTheImpersonationSwitchPastTheCache(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	api := fake.NewClientBuilder().WithScheme(s).WithObjects(argoCDSettings("false")).Build()
	cached := interceptor.NewClient(api, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cm, ok := obj.(*corev1.ConfigMap); ok {
				argoCDSettings("true").DeepCopyInto(cm)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := &PlatformReconciler{Client: cached, APIReader: api, Scheme: s, VClusterCfg: testVClusterCfg}
	if err := r.ensureAppProject(ctx, p); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}
	if got := projectClusterScopedKinds(t, api, p); len(got) != 0 {
		t.Errorf("the project admits cluster-scoped kinds %v on a cached switch, want none", got)
	}
}

// argoCDApplication is an Application in namespace, of project, with that
// destination.
func argoCDApplication(namespace, name, project string, destination map[string]interface{}) *unstructured.Unstructured {
	app := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"project": project, "destination": destination},
	}}
	app.SetGroupVersionKind(argoApplicationGVK)
	app.SetNamespace(namespace)
	app.SetName(name)
	return app
}

// TestTenantProjectWithholdsClusterScopedKindsFromAnApplicationElsewhere: an
// Application in the vcluster tier's project that names another cluster keeps the
// project from admitting any cluster-scoped kind, with impersonation on, because
// Argo CD goes on retrying its sync or its deletion there and would write with its
// own rights once the switch went off. One already being deleted counts, since
// that is when its hooks run. An Application of another project, or outside
// argocd, where Argo CD refuses this project's, closes nothing. Once each names
// the vcluster or is gone, the next pass admits every kind.
func TestTenantProjectWithholdsClusterScopedKindsFromAnApplicationElsewhere(t *testing.T) {
	ctx := context.Background()
	p := syncIdentityPlatform(isolationVCluster)
	server := func(s string) map[string]interface{} { return map[string]interface{}{"server": s, "namespace": "x"} }
	name := func(n string) map[string]interface{} { return map[string]interface{}{"name": n, "namespace": "x"} }
	own := vclusterInClusterServer(p)
	deleting := argoCDApplication(argoCDNamespace, "stray", p.Name, server(hostClusterServer))
	deleting.SetFinalizers([]string{"post-delete-finalizer.argocd.argoproj.io"})
	now := metav1.Now()
	deleting.SetDeletionTimestamp(&now)

	for _, tc := range []struct {
		name      string
		app       *unstructured.Unstructured
		elsewhere bool
	}{
		{"its vcluster by server", argoCDApplication(argoCDNamespace, "app", p.Name, server(own)), false},
		{"its vcluster by server, with a trailing slash", argoCDApplication(argoCDNamespace, "app", p.Name, server(own+"/")), false},
		{"its vcluster by the name it is registered under", argoCDApplication(argoCDNamespace, "app", p.Name, name(PlatformNamespace(p))), false},
		{"the host by server", argoCDApplication(argoCDNamespace, "stray", p.Name, server(hostClusterServer)), true},
		{"the host by name", argoCDApplication(argoCDNamespace, "stray", p.Name, name("in-cluster")), true},
		{"the host, being deleted", deleting, true},
		{"the host by server under the vcluster's name", argoCDApplication(argoCDNamespace, "stray", p.Name,
			map[string]interface{}{"server": hostClusterServer, "name": PlatformNamespace(p)}), true},
		{"another tenant's vcluster", argoCDApplication(argoCDNamespace, "stray", p.Name, server("https://vcluster.tenants-other.svc")), true},
		{"a server that only begins with its vcluster's", argoCDApplication(argoCDNamespace, "stray", p.Name, server(own+".example")), true},
		{"a name that only begins with its vcluster's", argoCDApplication(argoCDNamespace, "stray", p.Name, name(PlatformNamespace(p)+"2")), true},
		{"no destination", argoCDApplication(argoCDNamespace, "stray", p.Name, nil), true},
		{"the host, in another project", argoCDApplication(argoCDNamespace, "app", vclusterProjectName(p), server(hostClusterServer)), false},
		{"the host, outside argocd", argoCDApplication("elsewhere", "app", p.Name, server(hostClusterServer)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := syncIdentityScheme(t)
			p := p.DeepCopy()
			// An Application in its place is there throughout, so one elsewhere
			// closes the list whatever else the project holds.
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p.DeepCopy(), argoCDSettings("true"),
				argoCDApplication(argoCDNamespace, "alongside", p.Name, server(own)), tc.app).Build()
			r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
			if err := r.ensureAppProject(ctx, p); err != nil {
				t.Fatalf("ensureAppProject: %v", err)
			}
			got := projectClusterScopedKinds(t, cl, p)
			if !tc.elsewhere {
				if !reflect.DeepEqual(got, everyClusterScopedKind()) {
					t.Errorf("the project admits cluster-scoped kinds %v, want every kind", got)
				}
				checkAdmittedCondition(t, p, metav1.ConditionTrue, "Admitted")
				return
			}
			if len(got) != 0 {
				t.Errorf("the project admits cluster-scoped kinds %v while an Application in it names %v, want none", got, tc.app.Object["spec"])
			}
			checkAdmittedCondition(t, p, metav1.ConditionFalse, "ApplicationElsewhere", "1 do not", "stray the first")

			tc.app.SetFinalizers(nil)
			if err := cl.Update(ctx, tc.app); client.IgnoreNotFound(err) != nil {
				t.Fatalf("clear the Application's finalizers: %v", err)
			}
			if err := cl.Delete(ctx, tc.app); client.IgnoreNotFound(err) != nil {
				t.Fatalf("delete the Application: %v", err)
			}
			if err := r.ensureAppProject(ctx, p); err != nil {
				t.Fatalf("ensureAppProject once it is gone: %v", err)
			}
			if got := projectClusterScopedKinds(t, cl, p); !reflect.DeepEqual(got, everyClusterScopedKind()) {
				t.Errorf("the project admits cluster-scoped kinds %v once the Application is gone, want every kind", got)
			}
			checkAdmittedCondition(t, p, metav1.ConditionTrue, "Admitted")
		})
	}
}

// TestTenantProjectCountsApplicationsOnEveryPage: the operator reads argocd's
// Applications a page at a time, so a pass holds no more of them than a page
// however many there are. It counts the ones that name another cluster on every
// page, and the condition names the first.
func TestTenantProjectCountsApplicationsOnEveryPage(t *testing.T) {
	p := syncIdentityPlatform(isolationVCluster)
	app := func(name, server string) unstructured.Unstructured {
		return *argoCDApplication(argoCDNamespace, name, p.Name, map[string]interface{}{"server": server, "namespace": "x"})
	}
	own := vclusterInClusterServer(p)
	type page struct {
		apps []unstructured.Unstructured
		next string
	}
	pages := map[string]page{
		"":  {[]unstructured.Unstructured{app("in-place", own), app("stray", hostClusterServer)}, "2"},
		"2": {[]unstructured.Unstructured{app("in-place-too", own)}, "3"},
		"3": {[]unstructured.Unstructured{app("last-stray", hostClusterServer)}, ""},
	}
	var asked []string
	s := syncIdentityScheme(t)
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(argoCDSettings("true")).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			apps, ok := list.(*unstructured.UnstructuredList)
			if !ok || apps.GroupVersionKind() != argoApplicationListGVK {
				return c.List(ctx, list, opts...)
			}
			var o client.ListOptions
			o.ApplyOptions(opts)
			if o.Namespace != argoCDNamespace || o.Limit != applicationsPerPage {
				t.Errorf("listed the Applications of namespace %q, %d to a page, want %q and %d", o.Namespace, o.Limit, argoCDNamespace, applicationsPerPage)
			}
			asked = append(asked, o.Continue)
			apps.Items = pages[o.Continue].apps
			apps.SetContinue(pages[o.Continue].next)
			return nil
		},
	}).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
	if err := r.ensureAppProject(context.Background(), p); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}
	if want := []string{"", "2", "3"}; !slices.Equal(asked, want) {
		t.Errorf("asked for the pages %q, want each once, %q", asked, want)
	}
	if got := projectClusterScopedKinds(t, cl, p); len(got) != 0 {
		t.Errorf("the project admits cluster-scoped kinds %v with an Application elsewhere on the first page and the last, want none", got)
	}
	checkAdmittedCondition(t, p, metav1.ConditionFalse, "ApplicationElsewhere", "2 do not, stray the first")
}

// TestNoProjectTakesApplicationsFromAnotherNamespace: the operator looks for an
// Application that names another cluster in argocd alone. That is all of a
// project's Applications while the project names no sourceNamespaces, and neither
// project the operator writes for a Platform does.
func TestNoProjectTakesApplicationsFromAnotherNamespace(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	for _, isolation := range []string{"", isolationVCluster} {
		p := syncIdentityPlatform(isolation)
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p.DeepCopy(), argoCDSettings("true")).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
		if err := r.ensureAppProject(ctx, p); err != nil {
			t.Fatalf("ensureAppProject: %v", err)
		}
		if err := r.ensureVClusterSyncProject(ctx, p, r.VClusterCfg); err != nil {
			t.Fatalf("ensureVClusterSyncProject: %v", err)
		}
		var projects unstructured.UnstructuredList
		projects.SetGroupVersionKind(appProjectGVK.GroupVersion().WithKind("AppProjectList"))
		if err := cl.List(ctx, &projects); err != nil || len(projects.Items) != 2 {
			t.Fatalf("list the projects: %d, %v, want the Platform's and its vcluster Application's", len(projects.Items), err)
		}
		for i := range projects.Items {
			if from, found, err := unstructured.NestedFieldNoCopy(projects.Items[i].Object, "spec", "sourceNamespaces"); found || err != nil {
				t.Errorf("with isolation %q, the project %s takes Applications from the namespaces %v (%v), want argocd's alone", isolation, projects.Items[i].GetName(), from, err)
			}
		}
	}
}

// TestTenantProjectIsTakenBackAlone: before any step of a pass runs, a project that
// should no longer admit cluster-scoped kinds has its list emptied and nothing else
// in it changed, and the Platform's stored condition says why. That holds when the
// API server refuses the operator the switch or the Applications, since a list left
// open would stay open for as long as the operator's role lacked the read. A read
// that fails any other way leaves the list as it was. So does a write that fails,
// and the stored condition then goes on saying that the project admits the kinds.
// The withdrawal opens no list, and it neither asks why an empty one is empty nor
// changes a project another writer holds. Where an earlier pass changed the list and
// its write of the condition was refused, the condition is put right.
func TestTenantProjectIsTakenBackAlone(t *testing.T) {
	ctx := context.Background()
	isApplicationList := func(list client.ObjectList) bool {
		return list.GetObjectKind().GroupVersionKind() == argoApplicationListGVK
	}
	failSwitch := func(err error) interceptor.Funcs {
		return interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		}}
	}
	failApplications := func(err error) interceptor.Funcs {
		return interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if isApplicationList(list) {
				return err
			}
			return c.List(ctx, list, opts...)
		}}
	}
	forbidden := func(resource string) error {
		return apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("no grant"))
	}
	timedOut := apierrors.NewServerTimeout(schema.GroupResource{Resource: "anything"}, "read", 1)
	changed := apierrors.NewConflict(schema.GroupResource{Resource: "appprojects"}, "", errors.New("it has been modified"))
	switchTo := func(value string) func(*testing.T, client.Client, *platformv1alpha1.Platform) {
		return func(t *testing.T, cl client.Client, _ *platformv1alpha1.Platform) {
			t.Helper()
			if err := cl.Update(ctx, argoCDSettings(value)); err != nil {
				t.Fatalf("set the switch to %q: %v", value, err)
			}
		}
	}
	addStray := func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) {
		t.Helper()
		if err := cl.Create(ctx, argoCDApplication(argoCDNamespace, "stray", p.Name, map[string]interface{}{"server": hostClusterServer})); err != nil {
			t.Fatalf("write the stray Application: %v", err)
		}
	}
	rewriteProject := func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform, rewrite func(ap *unstructured.Unstructured) error) {
		t.Helper()
		ap := &unstructured.Unstructured{}
		ap.SetGroupVersionKind(appProjectGVK)
		if err := cl.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
			t.Fatalf("get the project: %v", err)
		}
		if err := errors.Join(rewrite(ap), cl.Update(ctx, ap)); err != nil {
			t.Fatalf("rewrite the project: %v", err)
		}
	}
	for _, tc := range []struct {
		name     string
		change   func(*testing.T, client.Client, *platformv1alpha1.Platform)
		funcs    interceptor.Funcs
		err      error
		open     bool
		reason   string
		mentions string
	}{
		{name: "nothing changed", open: true, reason: "Admitted"},
		{name: "impersonation went off", change: switchTo("false"), reason: "SyncImpersonationOff", mentions: argoCDImpersonationKey},
		{name: "an Application names the host", change: addStray, reason: "ApplicationElsewhere", mentions: "stray"},
		{name: "an Application names the host and impersonation went off", reason: "SyncImpersonationOff", mentions: argoCDImpersonationKey,
			change: func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) {
				t.Helper()
				addStray(t, cl, p)
				switchTo("false")(t, cl, p)
			}},
		{name: "the condition was not stored when the list was opened", open: true, reason: "Admitted",
			change: func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) {
				t.Helper()
				setClusterScopedKindsAdmitted(p, metav1.ConditionFalse, "SyncImpersonationOff", "as an earlier pass had it")
				if err := cl.Status().Update(ctx, p); err != nil {
					t.Fatalf("store the earlier condition: %v", err)
				}
			}},
		{name: "the condition was not stored when the list was emptied", reason: "SyncImpersonationOff", mentions: argoCDImpersonationKey,
			change: func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) {
				t.Helper()
				switchTo("false")(t, cl, p)
				rewriteProject(t, cl, p, func(ap *unstructured.Unstructured) error {
					return unstructured.SetNestedSlice(ap.Object, []interface{}{}, "spec", "clusterResourceWhitelist")
				})
			}},
		{name: "the condition was not stored when the list was emptied, and nothing holds it empty now", reason: "NotOpenedYet",
			change: func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) {
				t.Helper()
				rewriteProject(t, cl, p, func(ap *unstructured.Unstructured) error {
					return unstructured.SetNestedSlice(ap.Object, []interface{}{}, "spec", "clusterResourceWhitelist")
				})
			}},
		{name: "the operator may not read the switch", funcs: failSwitch(forbidden("configmaps")), reason: "ReadForbidden", mentions: "configmaps"},
		{name: "the operator may not list the Applications", funcs: failApplications(forbidden("applications")), reason: "ReadForbidden", mentions: "applications"},
		{name: "the switch does not read for now", funcs: failSwitch(timedOut), err: timedOut, open: true, reason: "Admitted"},
		{name: "the Applications do not read for now", funcs: failApplications(timedOut), err: timedOut, open: true, reason: "Admitted"},
		{name: "the project cannot be written", change: switchTo("false"), funcs: refuseProjectPatch(changed), err: changed, open: true, reason: "Admitted"},
		{name: "another writer holds the project", open: true, reason: "Admitted",
			change: func(t *testing.T, cl client.Client, p *platformv1alpha1.Platform) {
				t.Helper()
				switchTo("false")(t, cl, p)
				rewriteProject(t, cl, p, func(ap *unstructured.Unstructured) error {
					ap.SetLabels(map[string]string{LabelPlatform: "another"})
					return nil
				})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := syncIdentityScheme(t)
			p := syncIdentityPlatform(isolationVCluster)
			cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p, argoCDSettings("true")).Build()
			r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
			read := func() *unstructured.Unstructured {
				t.Helper()
				ap := &unstructured.Unstructured{}
				ap.SetGroupVersionKind(appProjectGVK)
				if err := cl.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
					t.Fatalf("get the project: %v", err)
				}
				return ap
			}
			withdraw := func(want error) {
				t.Helper()
				if err := r.withdrawTenantClusterScopedKinds(ctx, p); !errors.Is(err, want) {
					t.Fatalf("withdrawTenantClusterScopedKinds: %v, want %v", err, want)
				}
			}
			withdraw(nil) // before there is a project
			if err := r.ensureAppProject(ctx, p); err != nil {
				t.Fatalf("ensureAppProject: %v", err)
			}
			if err := r.storeConditions(ctx, p, nil); err != nil {
				t.Fatalf("storeConditions: %v", err)
			}
			if tc.change != nil {
				tc.change(t, cl, p)
			}
			before := read()

			r.Client = interceptor.NewClient(cl, tc.funcs)
			withdraw(tc.err)

			after := read()
			want := []interface{}{}
			if tc.open {
				want = everyClusterScopedKind()
			}
			if got := projectClusterScopedKinds(t, cl, p); !reflect.DeepEqual(got, want) {
				t.Errorf("the project admits cluster-scoped kinds %v, want %v", got, want)
			}
			for _, ap := range []*unstructured.Unstructured{before, after} {
				unstructured.RemoveNestedField(ap.Object, "spec", "clusterResourceWhitelist")
				ap.SetResourceVersion("")
			}
			if !reflect.DeepEqual(before.Object, after.Object) {
				t.Errorf("the rest of the project is %v, want it as it was, %v", after.Object, before.Object)
			}
			stored := &platformv1alpha1.Platform{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(p), stored); err != nil {
				t.Fatalf("get the Platform: %v", err)
			}
			status := metav1.ConditionFalse
			if tc.open {
				status = metav1.ConditionTrue
			}
			checkAdmittedCondition(t, stored, status, tc.reason, tc.mentions)
		})
	}

	t.Run("an empty list is not opened, nor what holds it empty read", func(t *testing.T) {
		s := syncIdentityScheme(t)
		p := syncIdentityPlatform(isolationVCluster)
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(argoCDSettings("false")).Build()
		r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
		if err := r.ensureAppProject(ctx, p); err != nil {
			t.Fatalf("ensureAppProject: %v", err)
		}
		switchTo("true")(t, cl, p)
		r.Client = interceptor.NewClient(cl, failSwitch(errors.New("the switch was read")))
		if err := r.withdrawTenantClusterScopedKinds(ctx, p); err != nil {
			t.Errorf("withdrawTenantClusterScopedKinds over an empty list: %v, want nil", err)
		}
		if got := projectClusterScopedKinds(t, cl, p); len(got) != 0 {
			t.Errorf("the withdrawal had the project admit %v", got)
		}
	})
}

// TestAPassTakesTheListBackBeforeItsFirstStep: once impersonation is off, a pass
// that fails at its first step has emptied the project's list and stored why,
// whatever the Platform's status says of the passes before it.
func TestAPassTakesTheListBackBeforeItsFirstStep(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("the API server refused the Namespace")
	vclusterReady := func(status metav1.ConditionStatus, reason string) []metav1.Condition {
		return []metav1.Condition{{Type: conditionVClusterReady, Status: status, Reason: reason, LastTransitionTime: metav1.Now()}}
	}
	const generation = 2
	for name, status := range map[string]platformv1alpha1.PlatformStatus{
		"no pass has reported":       {},
		"it was edited since":        {Phase: phaseReady, ObservedGeneration: generation - 1},
		"it is Ready":                {Phase: phaseReady, ObservedGeneration: generation, Conditions: vclusterReady(metav1.ConditionTrue, "Provisioned")},
		"its vcluster is installing": {Phase: phaseProvisioning, ObservedGeneration: generation, Conditions: vclusterReady(metav1.ConditionFalse, "Provisioning")},
		"its vcluster failed a pass": {Phase: phaseReady, ObservedGeneration: generation, Conditions: vclusterReady(metav1.ConditionFalse, "VClusterError")},
		"a pass found no Argo CD":    {Phase: phaseFailed, ObservedGeneration: generation, Conditions: vclusterReady(metav1.ConditionFalse, "ArgoCDRequired")},
		"the kill switch holds it":   {Phase: phaseSuspended, ObservedGeneration: generation, Conditions: vclusterReady(metav1.ConditionTrue, "Provisioned")},
	} {
		for _, admitted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, admitted condition stored %t", name, admitted), func(t *testing.T) {
				s := syncIdentityScheme(t)
				p := syncIdentityPlatform(isolationVCluster)
				p.Finalizers = []string{finalizerName}
				p.Generation = generation
				cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p, argoCDSettings("true")).Build()
				r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
				if err := r.ensureAppProject(ctx, p); err != nil {
					t.Fatalf("ensureAppProject: %v", err)
				}
				reported := status.DeepCopy()
				if admitted {
					reported.Conditions = append(reported.Conditions, p.Status.Conditions...)
				}
				p.Status = *reported
				if err := cl.Status().Update(ctx, p); err != nil {
					t.Fatalf("store the status: %v", err)
				}
				if err := cl.Update(ctx, argoCDSettings("false")); err != nil {
					t.Fatalf("turn the switch off: %v", err)
				}

				r.Client = interceptor.NewClient(cl, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Namespace); ok {
						return refused
					}
					return c.Get(ctx, key, obj, opts...)
				}})
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)}); !errors.Is(err, refused) {
					t.Fatalf("Reconcile: %v, want its first step's refusal", err)
				}
				if got := projectClusterScopedKinds(t, cl, p); len(got) != 0 {
					t.Errorf("after a pass that failed at its first step the project admits %v", got)
				}
				stored := &platformv1alpha1.Platform{}
				if err := cl.Get(ctx, client.ObjectKeyFromObject(p), stored); err != nil {
					t.Fatalf("get the Platform: %v", err)
				}
				checkAdmittedCondition(t, stored, metav1.ConditionFalse, "SyncImpersonationOff", argoCDImpersonationKey)
			})
		}
	}
}

// TestTheNamespaceTierTakesBackTheListItFinds: a vcluster-tier Platform deleted
// without its teardown leaves its project behind. Created again under the same name
// on the namespace tier, it empties that project's list before a step can fail.
func TestTheNamespaceTierTakesBackTheListItFinds(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("the API server refused the Namespace")
	s := syncIdentityScheme(t)
	before := syncIdentityPlatform(isolationVCluster)
	p := syncIdentityPlatform("namespace")
	p.Finalizers = []string{finalizerName}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(before, argoCDSettings("true")).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		}}).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
	if err := r.ensureAppProject(ctx, before); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}
	if got := projectClusterScopedKinds(t, cl, before); len(got) == 0 {
		t.Fatal("the vcluster tier's project admits nothing, so there is no list to take back")
	}
	if err := errors.Join(cl.Delete(ctx, before), cl.Create(ctx, p)); err != nil {
		t.Fatalf("create the Platform again: %v", err)
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)}); !errors.Is(err, refused) {
		t.Fatalf("Reconcile: %v, want its first step's refusal", err)
	}
	if got := projectClusterScopedKinds(t, cl, p); len(got) != 0 {
		t.Errorf("after a pass that failed at its first step the project admits %v", got)
	}
}

// TestAWithdrawalThatFailsHoldsUpNoStep: a pass whose withdrawal the API server
// refuses runs its steps all the same, and the last of them, which writes the whole
// project, empties the list.
func TestAWithdrawalThatFailsHoldsUpNoStep(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	p.Finalizers = []string{finalizerName}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p, argoCDSettings("true")).Build()
	r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
	if err := r.ensureAppProject(ctx, p); err != nil {
		t.Fatalf("ensureAppProject: %v", err)
	}
	if err := cl.Update(ctx, argoCDSettings("false")); err != nil {
		t.Fatalf("turn the switch off: %v", err)
	}
	refusals := 0
	refuse := refuseProjectPatch(errors.New("the API server refused the patch"))
	r.Client = interceptor.NewClient(cl, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		err := refuse.Patch(ctx, c, obj, patch, opts...)
		if err != nil {
			refusals++
		}
		return err
	}})
	// With no vcluster client the pass ends once its steps have run.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)}); !errors.Is(err, errVClusterFactoryUnset) {
		t.Fatalf("Reconcile: %v, want the pass to end at the vcluster tier", err)
	}
	if refusals != 1 {
		t.Fatalf("the API server refused %d patches of the project, want the withdrawal's alone", refusals)
	}
	if got := projectClusterScopedKinds(t, cl, p); len(got) != 0 {
		t.Errorf("after a pass whose withdrawal was refused the project admits %v", got)
	}
	stored := &platformv1alpha1.Platform{}
	if err := cl.Get(ctx, client.ObjectKeyFromObject(p), stored); err != nil {
		t.Fatalf("get the Platform: %v", err)
	}
	checkAdmittedCondition(t, stored, metav1.ConditionFalse, "SyncImpersonationOff", argoCDImpersonationKey)
}

// TestAListTheNextOperatorEmptiedStaysEmpty: an operator that lost its lease in the
// middle of a pass can go on with a switch it read as on, after the next operator has
// seen it off and emptied the list. The pass reads the project before the switch, and
// its write is held to the project it read, so it opens nothing.
func TestAListTheNextOperatorEmptiedStaysEmpty(t *testing.T) {
	ctx := context.Background()
	for name, edit := range map[string]func(p *platformv1alpha1.Platform){
		"a pass with nothing else to write": func(*platformv1alpha1.Platform) {},
		"a pass that writes the project":    func(p *platformv1alpha1.Platform) { p.Spec.Tenant = "another-team" },
	} {
		t.Run(name, func(t *testing.T) {
			s := syncIdentityScheme(t)
			p := syncIdentityPlatform(isolationVCluster)
			cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p, argoCDSettings("true")).Build()
			next := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
			if err := next.ensureAppProject(ctx, p); err != nil {
				t.Fatalf("ensureAppProject: %v", err)
			}
			edit(p)
			emptied := false
			late := &PlatformReconciler{Scheme: s, VClusterCfg: testVClusterCfg, Client: interceptor.NewClient(cl, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					err := c.Get(ctx, key, obj, opts...)
					if _, ok := obj.(*corev1.ConfigMap); ok && !emptied {
						emptied = true
						if err := errors.Join(cl.Update(ctx, argoCDSettings("false")), next.withdrawTenantClusterScopedKinds(ctx, p.DeepCopy())); err != nil {
							t.Fatalf("the next operator's pass: %v", err)
						}
					}
					return err
				},
			})}
			if err := late.ensureAppProject(ctx, p); err != nil && !apierrors.IsConflict(err) {
				t.Errorf("ensureAppProject: %v, want nil or a conflict", err)
			}
			if !emptied {
				t.Fatal("the pass never read the switch")
			}
			if got := projectClusterScopedKinds(t, cl, p); len(got) != 0 {
				t.Errorf("the project admits cluster-scoped kinds %v, want none, as the next operator left it", got)
			}
		})
	}
}

// TestNoProjectOpensForAPlatformThatIsGone: an operator held up in the middle of a pass
// can come back once the next one has emptied the project's list to tear the Platform
// down, or has deleted both. It opens no list then, in a project that is there or a new
// one, since no pass would come back to close it. What counts is what the API server
// holds, past the manager's cache.
func TestNoProjectOpensForAPlatformThatIsGone(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()
	unread := errors.New("the read failed")
	projects := map[string]func(ap *unstructured.Unstructured){
		"a new project":                 nil,
		"a project whose list is empty": func(*unstructured.Unstructured) {},
		"a project with no list": func(ap *unstructured.Unstructured) {
			unstructured.RemoveNestedField(ap.Object, "spec", "clusterResourceWhitelist")
		},
	}
	for name, tc := range map[string]struct {
		// stands is the Platform the API server holds, if any.
		stands func(p *platformv1alpha1.Platform) *platformv1alpha1.Platform
		err    error
		want   func(error) bool
	}{
		"still there":       {stands: func(p *platformv1alpha1.Platform) *platformv1alpha1.Platform { return p }, want: func(err error) bool { return err == nil }},
		"gone":              {want: apierrors.IsNotFound},
		"being deleted":     {stands: func(p *platformv1alpha1.Platform) *platformv1alpha1.Platform { p.DeletionTimestamp = &now; return p }, want: func(err error) bool { return errors.Is(err, errPlatformDeleted) }},
		"made again":        {stands: func(p *platformv1alpha1.Platform) *platformv1alpha1.Platform { p.UID = "another"; return p }, want: func(err error) bool { return errors.Is(err, errPlatformDeleted) }},
		"not read just now": {err: unread, want: func(err error) bool { return errors.Is(err, unread) }},
	} {
		for project, before := range projects {
			t.Run(name+", "+project, func(t *testing.T) {
				s := syncIdentityScheme(t)
				p := syncIdentityPlatform(isolationVCluster)
				p.UID, p.Finalizers = "this", []string{finalizerName}
				objects := []client.Object{argoCDSettings("false")}
				if tc.stands != nil {
					objects = append(objects, tc.stands(p.DeepCopy()))
				}
				api := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
				cached := interceptor.NewClient(api, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if stale, ok := obj.(*platformv1alpha1.Platform); ok {
						p.DeepCopyInto(stale)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				}})
				direct := interceptor.NewClient(api, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*platformv1alpha1.Platform); ok && tc.err != nil {
						return tc.err
					}
					return c.Get(ctx, key, obj, opts...)
				}})
				r := &PlatformReconciler{Client: cached, APIReader: direct, Scheme: s, VClusterCfg: testVClusterCfg}
				project := func() (*unstructured.Unstructured, error) {
					ap := &unstructured.Unstructured{}
					ap.SetGroupVersionKind(appProjectGVK)
					return ap, api.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap)
				}
				if before != nil {
					if err := r.ensureAppProject(ctx, p); err != nil {
						t.Fatalf("ensureAppProject with impersonation off: %v", err)
					}
					ap, err := project()
					before(ap)
					if err := errors.Join(err, api.Update(ctx, ap)); err != nil {
						t.Fatalf("set the project up: %v", err)
					}
				}
				if err := api.Update(ctx, argoCDSettings("true")); err != nil {
					t.Fatalf("turn impersonation on: %v", err)
				}

				err := r.ensureAppProject(ctx, p)
				if !tc.want(err) {
					t.Errorf("ensureAppProject: %v", err)
				}
				ap, read := project()
				if err != nil && before == nil {
					if !apierrors.IsNotFound(read) {
						t.Errorf("the project: %v, want none written", read)
					}
					return
				}
				if read != nil {
					t.Fatalf("get the project: %v", read)
				}
				var want []interface{}
				if err == nil {
					want = everyClusterScopedKind()
				}
				if got, _, _ := unstructured.NestedSlice(ap.Object, "spec", "clusterResourceWhitelist"); len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
					t.Errorf("the project admits cluster-scoped kinds %v, want %v", got, want)
				}
			})
		}
	}
}

// TestNoProjectOpensOnceItsPlatformIsTornDown: the next operator's teardown can run whole
// while one that is held up reads the project, or between its last read and the write
// that opens the list. Nothing is opened then. The Platform is read after its project, a
// new project is created with its list empty, and an update names a project that is no
// longer there.
func TestNoProjectOpensOnceItsPlatformIsTornDown(t *testing.T) {
	ctx := context.Background()
	for project, written := range map[string]bool{"a new project": false, "a project whose list is empty": true} {
		for _, moment := range []string{"as it is read", "as it is written"} {
			t.Run(project+", "+moment, func(t *testing.T) {
				s := syncIdentityScheme(t)
				p := syncIdentityPlatform(isolationVCluster)
				p.UID, p.Finalizers = "this", []string{finalizerName}
				cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(p).WithObjects(p, argoCDSettings("false")).Build()
				next := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
				if written {
					if err := next.ensureAppProject(ctx, p); err != nil {
						t.Fatalf("ensureAppProject with impersonation off: %v", err)
					}
				}
				if err := cl.Update(ctx, argoCDSettings("true")); err != nil {
					t.Fatalf("turn impersonation on: %v", err)
				}
				tornDown := false
				tearDown := func(at string, obj client.Object) {
					if tornDown || at != moment || obj.GetObjectKind().GroupVersionKind() != appProjectGVK {
						return
					}
					tornDown = true
					if err := cl.Delete(ctx, p.DeepCopy()); err != nil {
						t.Fatalf("delete the Platform: %v", err)
					}
					if _, err := next.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)}); err != nil {
						t.Fatalf("the next operator's teardown: %v", err)
					}
					if err := cl.Get(ctx, client.ObjectKeyFromObject(p), &platformv1alpha1.Platform{}); !apierrors.IsNotFound(err) {
						t.Fatalf("the Platform after the teardown: %v, want it gone", err)
					}
				}
				late := &PlatformReconciler{Scheme: s, VClusterCfg: testVClusterCfg, Client: interceptor.NewClient(cl, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						tearDown("as it is read", obj)
						return c.Get(ctx, key, obj, opts...)
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						tearDown("as it is written", obj)
						return c.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						tearDown("as it is written", obj)
						return c.Update(ctx, obj, opts...)
					},
				})}
				if err := late.ensureAppProject(ctx, p.DeepCopy()); err == nil {
					t.Error("ensureAppProject reported nothing for a Platform that is gone")
				}
				if !tornDown {
					t.Fatalf("the project was not reached %s", moment)
				}
				ap := &unstructured.Unstructured{}
				ap.SetGroupVersionKind(appProjectGVK)
				if err := client.IgnoreNotFound(cl.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap)); err != nil {
					t.Fatalf("get the project: %v", err)
				}
				if got, _, _ := unstructured.NestedSlice(ap.Object, "spec", "clusterResourceWhitelist"); len(got) != 0 {
					t.Errorf("the Platform is gone and its project admits cluster-scoped kinds %v, want none", got)
				}
			})
		}
	}
}

// refuseProjectPatch answers every patch of a project with err.
func refuseProjectPatch(err error) interceptor.Funcs {
	return interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if obj.GetObjectKind().GroupVersionKind() == appProjectGVK {
			return err
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}
}

// TestTenantProjectIsNotOpenedUnread: a pass that cannot read the impersonation
// switch, the project's Applications or the SLOPolicies whose holds it renders
// fails and leaves the project as it was, rather than opening the list, or lifting
// a hold, on what it did not see.
func TestTenantProjectIsNotOpenedUnread(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("the read failed")
	for name, funcs := range map[string]interceptor.Funcs{
		"the switch": {Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		}},
		"the Applications": {List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind() == argoApplicationListGVK {
				return refused
			}
			return c.List(ctx, list, opts...)
		}},
		"the SLOPolicies": {List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*governancev1alpha1.SLOPolicyList); ok {
				return refused
			}
			return c.List(ctx, list, opts...)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := syncIdentityScheme(t)
			p := syncIdentityPlatform(isolationVCluster)
			cl := fake.NewClientBuilder().WithScheme(s).WithObjects(p.DeepCopy(), argoCDSettings("true")).WithInterceptorFuncs(funcs).Build()
			r := &PlatformReconciler{Client: cl, Scheme: s, VClusterCfg: testVClusterCfg}
			if err := r.ensureAppProject(ctx, p); !errors.Is(err, refused) {
				t.Errorf("ensureAppProject = %v, want the failed read", err)
			}
			ap := &unstructured.Unstructured{}
			ap.SetGroupVersionKind(appProjectGVK)
			if err := cl.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); !apierrors.IsNotFound(err) {
				t.Errorf("the project after a failed read: %v, want none written", err)
			}
		})
	}
}

// TestVClusterTierProjectNamesNoRightsOnAnyOtherCluster: where a project names
// no identity for an Application's destination, Argo CD runs the Application's
// deletion there with its controller's own rights, impersonation on or off. So
// the vcluster tier's project names, for every cluster but the Platform's
// vcluster, a ServiceAccount the operator neither writes nor binds anywhere,
// and still the one inside the vcluster for the vcluster itself. The namespace
// tier's project, which admits no cluster-scoped kind, names its one destination
// alone.
func TestVClusterTierProjectNamesNoRightsOnAnyOtherCluster(t *testing.T) {
	ctx := context.Background()
	s := syncIdentityScheme(t)
	p := syncIdentityPlatform(isolationVCluster)
	host := fake.NewClientBuilder().WithScheme(s).Build()
	vc := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PlatformReconciler{Client: host, Scheme: s, VClusterCfg: testVClusterCfg}
	for step, write := range map[string]func() error{
		"ensureTenantSyncIdentity":   func() error { return r.ensureTenantSyncIdentity(ctx, p) },
		"ensureVClusterSyncIdentity": func() error { return r.ensureVClusterSyncIdentity(ctx, vc, p) },
		"ensureVClusterSyncProject":  func() error { return r.ensureVClusterSyncProject(ctx, p, r.VClusterCfg) },
	} {
		if err := write(); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
	}
	_, accounts := r.tenantDestinations(p)
	resolves := func(server, namespace string) string {
		ns, name, ok := argoCDSyncServiceAccount(accounts, server, namespace)
		if !ok {
			return "no identity: the Argo CD controller's own rights"
		}
		return ns + "/" + name
	}
	for _, server := range []string{hostClusterServer, "https://vcluster.tenants-other.svc", "https://203.0.113.7:6443"} {
		for _, namespace := range []string{PlatformNamespace(p), metav1.NamespaceSystem, argoCDNamespace, ""} {
			if got, want := resolves(server, namespace), PlatformNamespace(p)+"/"+tenantNoAccessServiceAccount; got != want {
				t.Errorf("an Application naming %s, namespace %q, is deleted as %s, want %s", server, namespace, got, want)
			}
		}
	}
	for _, namespace := range []string{"default", metav1.NamespaceSystem} {
		if got, want := resolves(vclusterInClusterServer(p), namespace), metav1.NamespaceSystem+"/"+tenantSyncServiceAccount; got != want {
			t.Errorf("an Application naming the Platform's vcluster, namespace %q, runs as %s, want %s", namespace, got, want)
		}
	}
	if destinations, accounts := r.tenantDestinations(syncIdentityPlatform("")); len(destinations) != 1 || len(accounts) != 1 {
		t.Errorf("the namespace tier's project names %v and identities for %v, want its one destination in each", destinations, accounts)
	}

	for cluster, cl := range map[string]client.Client{"host": host, "vcluster": vc} {
		var sas corev1.ServiceAccountList
		var bindings rbacv1.RoleBindingList
		var clusterBindings rbacv1.ClusterRoleBindingList
		for _, list := range []client.ObjectList{&sas, &bindings, &clusterBindings} {
			if err := cl.List(ctx, list); err != nil {
				t.Fatalf("list %T on the %s: %v", list, cluster, err)
			}
		}
		for _, sa := range sas.Items {
			if sa.Name == tenantNoAccessServiceAccount {
				t.Errorf("the operator wrote the ServiceAccount %s/%s on the %s, want it nowhere", sa.Namespace, sa.Name, cluster)
			}
		}
		if len(sas.Items) == 0 || len(bindings.Items)+len(clusterBindings.Items) == 0 {
			t.Errorf("the %s holds %d ServiceAccounts and %d bindings; this check would pass vacuously", cluster, len(sas.Items), len(bindings.Items)+len(clusterBindings.Items))
		}
		subjects := map[string][]rbacv1.Subject{}
		for _, b := range bindings.Items {
			subjects[b.Namespace+"/"+b.Name] = b.Subjects
		}
		for _, b := range clusterBindings.Items {
			subjects[b.Name] = b.Subjects
		}
		for binding, bound := range subjects {
			for _, subject := range bound {
				if subject.Kind != rbacv1.ServiceAccountKind || subject.Name == tenantNoAccessServiceAccount {
					t.Errorf("the %s's binding %s covers %s", cluster, binding, fmt.Sprintf("%s %s/%s", subject.Kind, subject.Namespace, subject.Name))
				}
			}
		}
	}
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
