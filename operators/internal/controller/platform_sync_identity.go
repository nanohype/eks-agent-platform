/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
func (r *PlatformReconciler) tenantDestinations(p *platformv1alpha1.Platform) (destinations, accounts []interface{}) {
	if p.Spec.Isolation != isolationVCluster {
		return []interface{}{map[string]interface{}{
				"server":    hostClusterServer,
				"namespace": PlatformNamespace(p),
			}}, []interface{}{map[string]interface{}{
				"server":                hostClusterServer,
				"namespace":             PlatformNamespace(p),
				"defaultServiceAccount": tenantSyncServiceAccount,
			}}
	}
	if r.VClusterCfg.ChartRepoURL == "" {
		return []interface{}{}, []interface{}{}
	}
	return []interface{}{map[string]interface{}{
			"server":    vclusterInClusterServer(p),
			"namespace": "*",
		}}, []interface{}{map[string]interface{}{
			"server":                vclusterInClusterServer(p),
			"namespace":             "*",
			"defaultServiceAccount": metav1.NamespaceSystem + ":" + tenantSyncServiceAccount,
		}}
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
