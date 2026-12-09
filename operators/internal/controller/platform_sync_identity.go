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
// switch is turned on once every Platform has reconciled under an operator that
// renders them (docs/runbooks/deploy-end-to-end.md).
const (
	// tenantSyncServiceAccount is the sync identity's ServiceAccount: in the
	// tenant namespace on the host, and in kube-system inside a vcluster.
	tenantSyncServiceAccount = "argocd-sync"

	// tenantSyncClusterRole is what a tenant's Applications may write in its
	// namespace. The operator chart ships it, aggregated from the ClusterRoles
	// labelled agents.nanohype.dev/aggregate-to-tenant-sync, so the platform can
	// widen it for a kind its tenants ship without an operator release.
	tenantSyncClusterRole = "eks-agent-platform-tenant-sync"

	// tenantSyncVClusterClusterRole is tenantSyncClusterRole and the vcluster
	// chart's host Role, for a vcluster-tier Platform. The Platform's vcluster
	// Application syncs through the same project into the host namespace, and
	// Kubernetes refuses a Role that grants more than its writer holds.
	tenantSyncVClusterClusterRole = "eks-agent-platform-tenant-sync-vcluster"

	// vclusterSyncBindingName binds the sync ServiceAccount inside a vcluster.
	vclusterSyncBindingName = "eks-agent-platform-argocd-sync"
)

// tenantSyncClusterRoleFor names the ClusterRole a Platform's sync identity is
// bound to: the vcluster tier's adds the vcluster syncer's host rights.
func tenantSyncClusterRoleFor(p *platformv1alpha1.Platform) string {
	if p.Spec.Isolation == isolationVCluster {
		return tenantSyncVClusterClusterRole
	}
	return tenantSyncClusterRole
}

// tenantDestinationServiceAccounts renders the AppProject's
// destinationServiceAccounts: one entry for each destination the project allows,
// so no destination is left without an identity once impersonation is on. A
// vcluster destination syncs as the sync ServiceAccount inside the vcluster.
func tenantDestinationServiceAccounts(p *platformv1alpha1.Platform, vcluster bool) []interface{} {
	accounts := []interface{}{
		map[string]interface{}{
			"server":                hostClusterServer,
			"namespace":             PlatformNamespace(p),
			"defaultServiceAccount": tenantSyncServiceAccount,
		},
	}
	if vcluster {
		accounts = append(accounts, map[string]interface{}{
			"server":                vclusterInClusterServer(p),
			"namespace":             "*",
			"defaultServiceAccount": metav1.NamespaceSystem + ":" + tenantSyncServiceAccount,
		})
	}
	return accounts
}

// ensureTenantSyncIdentity writes the Platform's sync ServiceAccount and binds it
// to its tier's ClusterRole in the tenant namespace. A RoleBinding's roleRef
// cannot change, so a Platform moving between tiers has its binding replaced.
func (r *PlatformReconciler) ensureTenantSyncIdentity(ctx context.Context, p *platformv1alpha1.Platform) error {
	ns := PlatformNamespace(p)
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: tenantSyncServiceAccount, Namespace: ns}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		sa.Labels = r.labelsForPlatform(p)
		return nil
	}); err != nil {
		return fmt.Errorf("ensure sync ServiceAccount: %w", err)
	}

	role := tenantSyncClusterRoleFor(p)
	key := client.ObjectKey{Namespace: ns, Name: tenantSyncServiceAccount}
	existing := &rbacv1.RoleBinding{}
	switch err := r.Get(ctx, key, existing); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("get sync RoleBinding: %w", err)
	case existing.RoleRef.Name != role:
		if err := r.Delete(ctx, existing); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("replace sync RoleBinding bound to %s: %w", existing.RoleRef.Name, err)
		}
	}
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: tenantSyncServiceAccount, Namespace: ns}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, rb, func() error {
		rb.Labels = r.labelsForPlatform(p)
		rb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}
		rb.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: tenantSyncServiceAccount, Namespace: ns}}
		return nil
	}); err != nil {
		return fmt.Errorf("ensure sync RoleBinding: %w", err)
	}
	return nil
}

// ensureVClusterSyncIdentity writes, inside the virtual cluster, the identity
// Argo CD syncs the tenant's Applications into it as: a ServiceAccount in
// kube-system bound to cluster-admin. That is what a sync into the vcluster holds
// today, through the vcluster's own kubeconfig: the tier gives the tenant an API
// server of its own, and what impersonation narrows is the host. Writes go
// through the vcluster client, never the host client.
func (r *PlatformReconciler) ensureVClusterSyncIdentity(ctx context.Context, vc client.Client, p *platformv1alpha1.Platform) error {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: tenantSyncServiceAccount, Namespace: metav1.NamespaceSystem}}
	if _, err := controllerutil.CreateOrUpdate(ctx, vc, sa, func() error {
		sa.Labels = r.labelsForPlatform(p)
		return nil
	}); err != nil {
		return fmt.Errorf("ensure vcluster-internal sync ServiceAccount: %w", err)
	}
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: vclusterSyncBindingName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, vc, crb, func() error {
		crb.Labels = r.labelsForPlatform(p)
		crb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}
		crb.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: tenantSyncServiceAccount, Namespace: metav1.NamespaceSystem}}
		return nil
	}); err != nil {
		return fmt.Errorf("ensure vcluster-internal sync ClusterRoleBinding: %w", err)
	}
	return nil
}
