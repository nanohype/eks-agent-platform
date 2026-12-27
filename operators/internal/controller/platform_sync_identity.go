/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// The identity Argo CD syncs a tenant's Applications as, once sync impersonation
// is on (application.sync.impersonation.enabled in argocd-cm). Without it a sync
// holds the Argo CD controller's own rights, every verb on every resource, so a
// tenant Application could bind itself any role in its namespace. With it,
// Kubernetes' escalation check holds every Role and RoleBinding a sync writes
// within the grants of the identity below.
//
// Every Platform carries it whether impersonation is on or not. Argo CD ignores
// a project's destinationServiceAccounts while the switch is off, and once it is
// on, by default, fails a sync that matches none, so rendering them only after
// seeing the switch would strand every tenant until its next reconcile. The
// switch covers every Application in the cluster, so it is turned on once every
// Platform has reconciled under an operator that renders them and every other
// project an Application syncs through names its own
// (docs/runbooks/deploy-end-to-end.md).
const (
	// tenantSyncServiceAccount is the sync identity's ServiceAccount: in the
	// tenant namespace on the host on the namespace tier, and in kube-system
	// inside the vcluster on the vcluster tier.
	tenantSyncServiceAccount = "argocd-sync"

	// tenantSyncClusterRole is what a tenant's Applications may write in its
	// namespace on the namespace tier. The operator chart ships it, aggregated from
	// the ClusterRoles labelled agents.nanohype.dev/aggregate-to-tenant-sync, so
	// the platform can widen it for a kind its tenants ship without an operator
	// release.
	tenantSyncClusterRole = "eks-agent-platform-tenant-sync"

	// tenantNoAccessServiceAccount is who a vcluster-tier Platform's project has
	// Argo CD write as on any cluster but the Platform's vcluster: a ServiceAccount
	// name in the tenant namespace on the host that the operator neither creates
	// nor binds, so it holds no grant.
	tenantNoAccessServiceAccount = "argocd-no-access"

	// vclusterSyncServiceAccount is the identity the operator's vcluster
	// Application syncs as, in the tenant namespace on the host. It is not the
	// tenant's: the Application syncs through a project of its own
	// (vclusterProjectName), so no Application of the tenant's can sync as it.
	// Nor can one run a pod as it, or as the vcluster's own vc-vcluster: on the
	// vcluster tier the Platform's project holds no destination on the host.
	vclusterSyncServiceAccount = "argocd-vcluster-sync"

	// vclusterSyncClusterRole is what the vcluster Application writes into the
	// host namespace: the vcluster chart's objects, and the grants of the host
	// Role among them, since Kubernetes refuses a Role that grants more than its
	// writer holds. The operator chart ships it, and
	// scripts/check-vcluster-chart.py holds it to exactly the pinned chart's
	// render.
	vclusterSyncClusterRole = "eks-agent-platform-vcluster-sync"

	// vclusterSyncBindingName binds the sync ServiceAccount inside a vcluster.
	vclusterSyncBindingName = "eks-agent-platform-argocd-sync"
)

// tenantDestinations renders the Platform's AppProject's destinations and its
// destinationServiceAccounts together, one identity for each destination, so
// none is left without one once impersonation is on. The namespace tier
// deploys into the tenant namespace on the host, as the sync ServiceAccount
// there. The vcluster tier deploys into its registered vcluster alone, as the
// sync ServiceAccount inside it, and holds no destination on the host, so no
// tenant Application writes beside the vcluster's control plane (ADR 0008). A
// vcluster-tier Platform with no vcluster configured has no destination at all.
//
// The vcluster tier's identities end in one for every other cluster, which holds
// no grant. An Application changed to name another cluster can still be written
// there (tenantClusterScopedKinds), and where no entry matches, its deletion runs
// with the Argo CD controller's own rights even with impersonation on.
func (r *PlatformReconciler) tenantDestinations(p *platformv1alpha1.Platform) (destinations, accounts []interface{}) {
	entry := func(server, namespace, account string) interface{} {
		return map[string]interface{}{"server": server, "namespace": namespace, "defaultServiceAccount": account}
	}
	if p.Spec.Isolation != isolationVCluster {
		destinations = []interface{}{map[string]interface{}{"server": hostClusterServer, "namespace": PlatformNamespace(p)}}
		return destinations, []interface{}{entry(hostClusterServer, PlatformNamespace(p), tenantSyncServiceAccount)}
	}
	if r.VClusterCfg.ChartRepoURL == "" {
		return []interface{}{}, []interface{}{}
	}
	destinations = []interface{}{map[string]interface{}{"server": vclusterInClusterServer(p), "namespace": "*"}}
	return destinations, []interface{}{
		entry(vclusterInClusterServer(p), "*", metav1.NamespaceSystem+":"+tenantSyncServiceAccount),
		// Argo CD takes the first entry that matches, so this one comes last.
		entry("*", "*", PlatformNamespace(p)+":"+tenantNoAccessServiceAccount),
	}
}

// tenantClusterScopedKinds is the list of cluster-scoped kinds a Platform's
// AppProject admits, given its destinations. It is every kind while the
// Platform's own vcluster is the one destination, Argo CD's sync impersonation is
// on, and every Application in the project names that vcluster. Otherwise it is
// empty. When the vcluster is the one destination, the ClusterScopedKindsAdmitted
// condition says which and, if the list is empty, why: the switch first, when
// both hold it empty.
//
// Argo CD holds a cluster-scoped kind to this list alone. An Application's
// destination is checked when Argo CD refreshes the Application, not when it
// writes such a kind, so when one is changed to name the host, the rest of a sync
// already running is written there, and so are the hooks of its deletion. The
// tenant writes the source both come from, and one ClusterRoleBinding in it would
// make the tenant cluster-admin on the host.
//
// With impersonation on, the project's identity for every cluster but the
// vcluster holds nothing (tenantDestinations), so neither lands. An Application
// that already names another cluster keeps the list empty even so. One left from
// a namespace-tier Platform of the same name, say, whose sync or deletion Argo CD
// goes on retrying, would land as soon as impersonation was switched off, before
// the operator's next pass.
//
// Inside its vcluster a tenant's syncs run as cluster-admin
// (ensureVClusterSyncIdentity). Nothing they write there becomes a cluster-scoped
// object on the host, because the vcluster is granted nothing on the host outside
// the tenant namespace. scripts/check-vcluster-chart.py holds the pinned chart to
// that.
func (r *PlatformReconciler) tenantClusterScopedKinds(ctx context.Context, p *platformv1alpha1.Platform, destinations []interface{}) ([]interface{}, error) {
	none := []interface{}{}
	outsideVCluster := func(destination interface{}) bool {
		d, _ := destination.(map[string]interface{})
		return d["server"] != vclusterInClusterServer(p)
	}
	if len(destinations) == 0 || slices.ContainsFunc(destinations, outsideVCluster) {
		return none, nil
	}
	impersonates, err := r.argoCDImpersonates(ctx)
	if err != nil {
		return nil, err
	}
	if !impersonates {
		setClusterScopedKindsAdmitted(p, metav1.ConditionFalse, "SyncImpersonationOff",
			"the project admits no cluster-scoped kind until Argo CD's sync impersonation is on: "+
				argoCDImpersonationKey+" in "+argoCDSettingsConfigMap)
		return none, nil
	}
	elsewhere, err := r.applicationsOutsideVCluster(ctx, p)
	if err != nil {
		return nil, err
	}
	if len(elsewhere) > 0 {
		setClusterScopedKindsAdmitted(p, metav1.ConditionFalse, "ApplicationElsewhere", fmt.Sprintf(
			"the project admits no cluster-scoped kind until every Application in it names the Platform's own vcluster: %d do not, %s the first of them",
			len(elsewhere), elsewhere[0]))
		return none, nil
	}
	setClusterScopedKindsAdmitted(p, metav1.ConditionTrue, "Admitted",
		"the project admits every cluster-scoped kind, into the Platform's own vcluster")
	return []interface{}{map[string]interface{}{"group": "*", "kind": "*"}}, nil
}

// conditionClusterScopedKindsAdmitted reports whether a vcluster-tier Platform's
// project admits cluster-scoped kinds.
const conditionClusterScopedKindsAdmitted = "ClusterScopedKindsAdmitted"

func setClusterScopedKindsAdmitted(p *platformv1alpha1.Platform, status metav1.ConditionStatus, reason, message string) {
	upsertCondition(&p.Status.Conditions, metav1.Condition{
		Type:               conditionClusterScopedKindsAdmitted,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: p.Generation,
	})
}

// Where Argo CD keeps the sync impersonation switch.
const (
	argoCDSettingsConfigMap = "argocd-cm"
	argoCDImpersonationKey  = "application.sync.impersonation.enabled"
)

// argoCDImpersonates reports whether Argo CD's sync impersonation is on. Argo CD
// takes "true" alone as on, and so does this.
func (r *PlatformReconciler) argoCDImpersonates(ctx context.Context) (bool, error) {
	var settings corev1.ConfigMap
	key := client.ObjectKey{Namespace: argoCDNamespace, Name: argoCDSettingsConfigMap}
	if err := r.directReads().Get(ctx, key, &settings); client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("read whether Argo CD's sync impersonation is on: %w", err)
	}
	return settings.Data[argoCDImpersonationKey] == "true", nil
}

// applicationsPerPage bounds how many Applications one read holds in memory. An
// Application carries its whole sync status, argocd holds every tenant's, and a
// pass over each vcluster-tier Platform reads them all.
const applicationsPerPage = 50

// applicationsOutsideVCluster names each Application in the Platform's project
// whose destination is not the Platform's own vcluster, by the server or the name
// it is registered under (ensureVClusterClusterSecret). It reads argocd alone:
// the project names no sourceNamespaces, so Argo CD refuses one of its
// Applications in any other namespace. The manager caches no unstructured object,
// so the list is what the API server holds now.
func (r *PlatformReconciler) applicationsOutsideVCluster(ctx context.Context, p *platformv1alpha1.Platform) ([]string, error) {
	var elsewhere []string
	next := ""
	for {
		var page unstructured.UnstructuredList
		page.SetGroupVersionKind(argoApplicationListGVK)
		if err := r.List(ctx, &page, client.InNamespace(argoCDNamespace), client.Limit(applicationsPerPage), client.Continue(next)); err != nil {
			return nil, fmt.Errorf("list the Applications in the Platform's project: %w", err)
		}
		for i := range page.Items {
			app := &page.Items[i]
			if project, _, _ := unstructured.NestedString(app.Object, "spec", "project"); project != p.Name {
				continue
			}
			server, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "server")
			name, _, _ := unstructured.NestedString(app.Object, "spec", "destination", "name")
			// Argo CD finds a cluster by its server with or without a trailing slash.
			if strings.TrimRight(server, "/") == vclusterInClusterServer(p) || (server == "" && name == PlatformNamespace(p)) {
				continue
			}
			elsewhere = append(elsewhere, app.GetName())
		}
		if next = page.GetContinue(); next == "" {
			return elsewhere, nil
		}
	}
}

// closeTenantClusterScopedKinds empties the list of cluster-scoped kinds the
// Platform's project admits, and stores the condition that says so. It is the
// vcluster tier's first teardown step, before a deleted Application's hooks run
// under the project. The project outlives the vcluster, and a tenant can hold the
// vcluster's uninstall with a pod that will not stop. No pass renders the project
// in that time, so a list left open would stay open after impersonation went off.
// A project that is gone, or that another writer holds, is left as it is. The
// patch is held to the object read, as deleteOwnedProject's delete is.
func (r *PlatformReconciler) closeTenantClusterScopedKinds(ctx context.Context, p *platformv1alpha1.Platform) error {
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	if err := r.Get(ctx, client.ObjectKey{Namespace: argoCDNamespace, Name: p.Name}, ap); err != nil {
		if apierrors.IsNotFound(err) || isNoKindMatch(err) {
			return nil
		}
		return fmt.Errorf("read the Platform's project: %w", err)
	}
	if checkProjectOwner(ap, p) != nil {
		return nil
	}
	empty := client.RawPatch(types.MergePatchType, fmt.Appendf(nil,
		`{"metadata":{"resourceVersion":%q},"spec":{"clusterResourceWhitelist":[]}}`, ap.GetResourceVersion()))
	if err := r.Patch(ctx, ap, empty); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("have the Platform's project admit no cluster-scoped kind: %w", err)
	}
	stored := slices.Clone(p.Status.Conditions)
	setClusterScopedKindsAdmitted(p, metav1.ConditionFalse, "PlatformDeleted",
		"the project admits no cluster-scoped kind: the Platform is being deleted")
	return r.storeConditions(ctx, p, stored)
}

// ensureTenantSyncIdentity writes the Platform's sync ServiceAccount and binds it
// to tenantSyncClusterRole in the tenant namespace, on the namespace tier. On the
// vcluster tier the tenant's syncs go into the vcluster alone, as the identity
// inside it (ensureVClusterSyncIdentity), so nothing is written on the host. The
// binding is read past the manager's cache (directReads), so the operator holds
// no informer over every RoleBinding in the cluster, and a binding
// ensureSyncBinding has just deleted is never read back from it.
func (r *PlatformReconciler) ensureTenantSyncIdentity(ctx context.Context, p *platformv1alpha1.Platform) error {
	if p.Spec.Isolation == isolationVCluster {
		return nil
	}
	if err := r.ensureSyncServiceAccount(ctx, p, tenantSyncServiceAccount); err != nil {
		return fmt.Errorf("ensure sync ServiceAccount: %w", err)
	}
	if err := r.ensureHostSyncBinding(ctx, p, tenantSyncServiceAccount, tenantSyncClusterRole); err != nil {
		return fmt.Errorf("ensure sync RoleBinding: %w", err)
	}
	return nil
}

// ensureSyncServiceAccount writes the ServiceAccount name, one of the identities
// Argo CD syncs as, in the Platform's tenant namespace under its labels.
func (r *PlatformReconciler) ensureSyncServiceAccount(ctx context.Context, p *platformv1alpha1.Platform, name string) error {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: PlatformNamespace(p)}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		sa.Labels = r.labelsForPlatform(p)
		return nil
	})
	return err
}

// ensureHostSyncBinding binds the ServiceAccount sa in the Platform's tenant
// namespace to the ClusterRole role, under the ServiceAccount's own name. The
// operator is the binding's only writer, so a binding it had to write again was
// changed by someone else, most likely a sync. The write undoes it; the event is
// what lets anyone see that it happened.
func (r *PlatformReconciler) ensureHostSyncBinding(ctx context.Context, p *platformv1alpha1.Platform, sa, role string) error {
	ns := PlatformNamespace(p)
	rewritten, err := ensureSyncBinding(ctx, r.directReads(),
		func() *rbacv1.RoleBinding {
			return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: sa, Namespace: ns}}
		},
		func(b *rbacv1.RoleBinding) *rbacv1.RoleRef { return &b.RoleRef },
		rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
		func(b *rbacv1.RoleBinding) {
			b.Labels = r.labelsForPlatform(p)
			b.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sa, Namespace: ns}}
		},
	)
	if err != nil {
		return err
	}
	if rewritten {
		r.recordWarning(p, "SyncBindingRewritten", "RewriteSyncBinding",
			"the %s RoleBinding in %s differed from what the operator writes, and was written again", sa, ns)
	}
	return nil
}

// ensureVClusterSyncIdentity writes, inside the virtual cluster, the identity
// Argo CD syncs the tenant's Applications into it as: a ServiceAccount in
// kube-system bound to cluster-admin, the rights the vcluster's own kubeconfig
// gives Argo CD there. The tier gives the tenant an API server of its own, and
// what impersonation narrows is the host. Writes go through the vcluster client,
// which reads the vcluster's API server directly, never the host client.
func (r *PlatformReconciler) ensureVClusterSyncIdentity(ctx context.Context, vc client.Client, p *platformv1alpha1.Platform) error {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: tenantSyncServiceAccount, Namespace: metav1.NamespaceSystem}}
	if _, err := controllerutil.CreateOrUpdate(ctx, vc, sa, func() error {
		sa.Labels = r.labelsForPlatform(p)
		return nil
	}); err != nil {
		return fmt.Errorf("ensure vcluster-internal sync ServiceAccount: %w", err)
	}
	ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}
	if _, err := ensureSyncBinding(ctx, vc,
		func() *rbacv1.ClusterRoleBinding {
			return &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: vclusterSyncBindingName}}
		},
		func(b *rbacv1.ClusterRoleBinding) *rbacv1.RoleRef { return &b.RoleRef },
		ref,
		func(b *rbacv1.ClusterRoleBinding) {
			b.Labels = r.labelsForPlatform(p)
			b.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: tenantSyncServiceAccount, Namespace: metav1.NamespaceSystem}}
		},
	); err != nil {
		return fmt.Errorf("ensure vcluster-internal sync ClusterRoleBinding: %w", err)
	}
	return nil
}

// ensureSyncBinding writes the binding newBinding names, bound to ref and filled
// by fill. A binding's roleRef cannot change once written, and the tenant's own
// syncs can rewrite the bindings in its namespace and in its vcluster, so a live
// binding under that name bound to any other role, whoever wrote it, is deleted
// and written again. Without that, one rewrite would fail this step on every
// pass, and every reconcile step after it. The replaced binding loses its
// finalizers first, so its delete completes before the write. c must read past
// any cache, or the write could find the deleted binding still there. It reports
// whether it rewrote a binding that was there, replaced or updated; writing one
// that was missing is not a rewrite.
func ensureSyncBinding[B client.Object](ctx context.Context, c client.Client, newBinding func() B, roleRef func(B) *rbacv1.RoleRef, ref rbacv1.RoleRef, fill func(B)) (bool, error) {
	live := newBinding()
	replaced := false
	switch err := c.Get(ctx, client.ObjectKeyFromObject(live), live); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return false, fmt.Errorf("read it: %w", err)
	case *roleRef(live) != ref:
		bound := *roleRef(live)
		if len(live.GetFinalizers()) > 0 {
			live.SetFinalizers(nil)
			if err := c.Update(ctx, live); client.IgnoreNotFound(err) != nil {
				return false, fmt.Errorf("clear the finalizers of the one bound to %s %s: %w", bound.Kind, bound.Name, err)
			}
		}
		if err := c.Delete(ctx, live); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("delete the one bound to %s %s: %w", bound.Kind, bound.Name, err)
		}
		replaced = true
	}
	want := newBinding()
	result, err := controllerutil.CreateOrUpdate(ctx, c, want, func() error {
		*roleRef(want) = ref
		fill(want)
		return nil
	})
	if err != nil {
		return false, err
	}
	return replaced || result == controllerutil.OperationResultUpdated, nil
}

// directReads is Client with its Get read through APIReader, past the manager's
// cache. With no APIReader set, as in unit tests that build the reconciler
// directly, it is Client.
func (r *PlatformReconciler) directReads() client.Client {
	if r.APIReader == nil {
		return r.Client
	}
	return directGets{Client: r.Client, reader: r.APIReader}
}

// directGets is a client whose Get reads through reader. Every other call,
// writes included, goes through the embedded client.
type directGets struct {
	client.Client
	reader client.Reader
}

func (d directGets) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return d.reader.Get(ctx, key, obj, opts...)
}
