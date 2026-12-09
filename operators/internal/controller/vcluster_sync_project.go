/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// The operator's vcluster Application syncs the vcluster chart into the tenant
// namespace through an Argo CD project of its own, not the Platform's. The chart
// writes a Role carrying exec, attach and port-forward on pods, and Kubernetes
// admits a Role only from an identity that holds its grants. In the Platform's
// own project, the identity every tenant Application syncs into the host
// namespace as would have to hold them too. In a project that admits only the
// vcluster chart's repository, the grants belong to the vcluster Application's
// identity alone, and the tenant's stays bound to tenantSyncClusterRole on both
// tiers.

// vclusterProjectName names the vcluster Application's project, keyed on the
// tenant namespace, which no two Platforms share, as the vcluster's Argo CD
// cluster Secret is.
func vclusterProjectName(p *platformv1alpha1.Platform) string {
	return safeConcatName(PlatformNamespace(p), "vcluster")
}

// ensureVClusterSyncProject writes the vcluster Application's sync identity, its
// ServiceAccount bound to vclusterSyncClusterRole in the tenant namespace, and
// then the project that names it, so the project never names an identity the
// operator has not written. The project admits the pinned chart's repository and
// the tenant namespace alone, and no cluster-scoped kind.
func (r *PlatformReconciler) ensureVClusterSyncProject(ctx context.Context, p *platformv1alpha1.Platform, cfg VClusterConfig) error {
	ns := PlatformNamespace(p)
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: vclusterSyncServiceAccount, Namespace: ns}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		sa.Labels = r.labelsForPlatform(p)
		return nil
	}); err != nil {
		return fmt.Errorf("ensure vcluster sync ServiceAccount: %w", err)
	}
	if err := r.ensureHostSyncBinding(ctx, p, vclusterSyncServiceAccount, vclusterSyncClusterRole); err != nil {
		return fmt.Errorf("ensure vcluster sync RoleBinding: %w", err)
	}

	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	ap.SetName(vclusterProjectName(p))
	ap.SetNamespace(argoCDNamespace)
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, ap, func() error {
		ap.SetLabels(r.labelsForPlatform(p))
		destination := map[string]interface{}{"server": hostClusterServer, "namespace": ns}
		spec := map[string]interface{}{
			"description":                fmt.Sprintf("The vcluster Application of Platform %s (tenant %s)", p.Name, p.Spec.Tenant),
			"sourceRepos":                []interface{}{cfg.ChartRepoURL},
			"destinations":               []interface{}{destination},
			"namespaceResourceWhitelist": []interface{}{map[string]interface{}{"group": "*", "kind": "*"}},
			"namespaceResourceBlacklist": tenantDeniedNamespacedKinds(),
			"destinationServiceAccounts": []interface{}{map[string]interface{}{
				"server":                hostClusterServer,
				"namespace":             ns,
				"defaultServiceAccount": vclusterSyncServiceAccount,
			}},
		}
		return unstructured.SetNestedField(ap.Object, spec, "spec")
	}); err != nil {
		return fmt.Errorf("ensure vcluster AppProject: %w", err)
	}
	return nil
}

// deleteVClusterProject removes the vcluster Application's project. It runs once
// the vcluster's host objects are gone: Argo CD uninstalls the release through
// that project's sync identity, so the project outlives the uninstall. The
// identity itself goes with the tenant namespace.
func (r *PlatformReconciler) deleteVClusterProject(ctx context.Context, p *platformv1alpha1.Platform) error {
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	ap.SetName(vclusterProjectName(p))
	ap.SetNamespace(argoCDNamespace)
	if err := r.Delete(ctx, ap); err != nil && !apierrors.IsNotFound(err) && !isNoKindMatch(err) {
		return fmt.Errorf("delete vcluster AppProject: %w", err)
	}
	return nil
}
