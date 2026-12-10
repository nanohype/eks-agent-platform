/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"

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

// ensureVClusterSyncProject writes the vcluster Application's project, then the
// identity it names. The project admits the pinned chart's repository and the
// tenant namespace alone, and no cluster-scoped kind. It carries the same SLO
// burn-rate hold as the Platform's project, rendered from the same SLOPolicy
// state, so an engaged hold stops the vcluster Application's syncs as it stops
// the tenant's (ADR 0009). It comes first, so a project name another writer
// holds stops the pass before the operator writes an identity that no project
// of this Platform's names. Nothing syncs through the project before the
// vcluster Application, written after both, names it.
func (r *PlatformReconciler) ensureVClusterSyncProject(ctx context.Context, p *platformv1alpha1.Platform, cfg VClusterConfig) error {
	return r.writeVClusterSyncProject(ctx, p, cfg, func(*unstructured.Unstructured) ([]interface{}, error) {
		return r.sloHoldWindows(ctx, p)
	})
}

// ensureVClusterSyncProjectForUninstall writes the same project and identity for
// teardown, keeping whatever sync windows the project carries. It reads no
// SLOPolicy, so a teardown never waits on SLO state, and Argo CD's finalizer
// deletes an Application whatever its project's windows say.
func (r *PlatformReconciler) ensureVClusterSyncProjectForUninstall(ctx context.Context, p *platformv1alpha1.Platform, cfg VClusterConfig) error {
	return r.writeVClusterSyncProject(ctx, p, cfg, func(live *unstructured.Unstructured) ([]interface{}, error) {
		windows, _, err := unstructured.NestedSlice(live.Object, "spec", "syncWindows")
		return windows, err
	})
}

// writeVClusterSyncProject writes the vcluster Application's project with the
// sync windows holdWindows gives for the project as it stands, then the identity
// the project names.
func (r *PlatformReconciler) writeVClusterSyncProject(ctx context.Context, p *platformv1alpha1.Platform, cfg VClusterConfig,
	holdWindows func(live *unstructured.Unstructured) ([]interface{}, error),
) error {
	ns := PlatformNamespace(p)
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(appProjectGVK)
	ap.SetName(vclusterProjectName(p))
	ap.SetNamespace(argoCDNamespace)
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, ap, func() error {
		if err := checkProjectOwner(ap, p); err != nil {
			return err
		}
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
		windows, err := holdWindows(ap)
		if err != nil {
			return err
		}
		if len(windows) > 0 {
			spec["syncWindows"] = windows
		}
		return unstructured.SetNestedField(ap.Object, spec, "spec")
	}); err != nil {
		return r.warnIfProjectNotOwned(p, fmt.Errorf("ensure vcluster AppProject: %w", err))
	}
	return r.ensureVClusterApplicationIdentity(ctx, p)
}

// ensureVClusterApplicationIdentity writes the identity the vcluster Application
// syncs as once Argo CD's sync impersonation is on: its ServiceAccount in the
// tenant namespace, bound there to vclusterSyncClusterRole.
func (r *PlatformReconciler) ensureVClusterApplicationIdentity(ctx context.Context, p *platformv1alpha1.Platform) error {
	if err := r.ensureSyncServiceAccount(ctx, p, vclusterSyncServiceAccount); err != nil {
		return fmt.Errorf("ensure vcluster sync ServiceAccount: %w", err)
	}
	if err := r.ensureHostSyncBinding(ctx, p, vclusterSyncServiceAccount, vclusterSyncClusterRole); err != nil {
		return fmt.Errorf("ensure vcluster sync RoleBinding: %w", err)
	}
	return nil
}

// deleteVClusterProject removes the vcluster Application's project, if the
// operator wrote it for this Platform. Teardown runs it last, once the vcluster
// Application is gone: Argo CD uninstalls the release through this project, and
// once sync impersonation is on as the identity it names, so the project must
// outlive the Application. The identity goes with the tenant namespace.
func (r *PlatformReconciler) deleteVClusterProject(ctx context.Context, p *platformv1alpha1.Platform) error {
	if err := r.deleteOwnedProject(ctx, p, vclusterProjectName(p)); err != nil {
		return fmt.Errorf("delete vcluster AppProject: %w", err)
	}
	return nil
}
