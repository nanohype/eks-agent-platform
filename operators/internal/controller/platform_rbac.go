/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// impersonateResourceName is the cluster-scoped name shared by the ClusterRole
// and ClusterRoleBinding that let a Platform's tenant ServiceAccount
// impersonate its named operators. Keyed off the (already unique, length-safe)
// tenant namespace so two Platforms never collide on a cluster-global name.
func impersonateResourceName(p *platformv1alpha1.Platform) string {
	return PlatformNamespace(p) + "-impersonate"
}

// impersonateRules lets their holder act as the operators named and as no one
// else. The list must not be empty: a rule that names no one covers everyone.
func impersonateRules(operators []string) []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{{
		APIGroups:     []string{""},
		Resources:     []string{"users"},
		Verbs:         []string{"impersonate"},
		ResourceNames: operators,
	}}
}

// impersonatesUsers reports whether a rule lets its holder act as the users it
// names. A name in any other rule puts no one on the grant.
func impersonatesUsers(rule rbacv1.PolicyRule) bool {
	return slices.Contains(rule.APIGroups, "") &&
		slices.Contains(rule.Resources, "users") &&
		slices.Contains(rule.Verbs, "impersonate")
}

// withdrawOperatorImpersonateRBAC takes everyone off a Platform's impersonate
// grant whom spec.attribution does not name, and removes the grant when no one is
// left on it. It adds no one: ensureOperatorImpersonateRBAC does, and writes the
// rest of the grant.
//
// It writes nothing else the Platform declares, its labels included, so no other
// setting can have the write refused. And it reads past the manager's cache, which
// can trail the operator's own last write: a person added and at once taken off
// again would look never to have been on the grant.
func (r *PlatformReconciler) withdrawOperatorImpersonateRBAC(ctx context.Context, p *platformv1alpha1.Platform) error {
	if p.Spec.Attribution == nil {
		return r.revokeOperatorImpersonateRBAC(ctx, p)
	}
	name := impersonateResourceName(p)
	cr := &rbacv1.ClusterRole{}
	if err := r.directReads().Get(ctx, types.NamespacedName{Name: name}, cr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read impersonate ClusterRole %s: %w", name, err)
	}
	var kept []string
	for _, rule := range cr.Rules {
		if !impersonatesUsers(rule) {
			continue
		}
		for _, operator := range rule.ResourceNames {
			if slices.Contains(p.Spec.Attribution.Operators, operator) {
				kept = append(kept, operator)
			}
		}
	}
	if len(kept) == 0 {
		return r.deleteOperatorImpersonateRBAC(ctx, p)
	}
	rules := impersonateRules(kept)
	if equality.Semantic.DeepEqual(cr.Rules, rules) {
		return nil
	}
	cr.Rules = rules
	if err := r.Update(ctx, cr); err != nil {
		return fmt.Errorf("narrow impersonate ClusterRole %s: %w", name, err)
	}
	return nil
}

// ensureOperatorImpersonateRBAC provisions the apiserver half of attribution:
// a ClusterRole granting `impersonate` on exactly the Platform's operator
// users, bound to the tenant-runtime ServiceAccount. fab's session kubeconfig
// authenticates with that SA's token while impersonating the operator, so the
// apiserver audit log records impersonatedUser=<operator>.
//
// Scoped to the named users only (never `impersonate *`), so the SA can act as
// the listed humans and no one else. Cluster-scoped resources can't be GC'd via
// an OwnerReference from the namespaced Platform, so cleanup runs through
// deleteOperatorImpersonateRBAC in the finalizer (same pattern as the tenant
// namespace).
func (r *PlatformReconciler) ensureOperatorImpersonateRBAC(ctx context.Context, p *platformv1alpha1.Platform) error {
	if p.Spec.Attribution == nil {
		return nil
	}
	name := impersonateResourceName(p)
	// Read past the cache, as withdrawOperatorImpersonateRBAC does, whose own write
	// earlier in the pass the cache may not hold yet.
	c := r.directReads()

	cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, cr, func() error {
		cr.Labels = r.labelsForPlatform(p)
		cr.Rules = impersonateRules(p.Spec.Attribution.Operators)
		return nil
	}); err != nil {
		return fmt.Errorf("ensure impersonate ClusterRole %s: %w", name, err)
	}

	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if _, err := controllerutil.CreateOrUpdate(ctx, c, crb, func() error {
		crb.Labels = r.labelsForPlatform(p)
		crb.RoleRef = rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     name,
		}
		crb.Subjects = []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      tenantSAName,
			Namespace: PlatformNamespace(p),
		}}
		return nil
	}); err != nil {
		return fmt.Errorf("ensure impersonate ClusterRoleBinding %s: %w", name, err)
	}
	return nil
}

// deleteOperatorImpersonateRBAC removes the impersonate ClusterRole +
// ClusterRoleBinding. The grant ends once either is gone, so a delete that fails
// does not stop the other. Tolerates NotFound so non-attribution Platforms and
// re-runs are safe no-ops.
func (r *PlatformReconciler) deleteOperatorImpersonateRBAC(ctx context.Context, p *platformv1alpha1.Platform) error {
	name := impersonateResourceName(p)
	var errs []error
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := r.Delete(ctx, crb); err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("delete impersonate ClusterRoleBinding %s: %w", name, err))
	}
	cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := r.Delete(ctx, cr); err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("delete impersonate ClusterRole %s: %w", name, err))
	}
	return errors.Join(errs...)
}

// revokeOperatorImpersonateRBAC removes a Platform's impersonate grant. It
// reads both objects first, past the manager's cache, so a Platform that never
// held the grant sends no delete.
func (r *PlatformReconciler) revokeOperatorImpersonateRBAC(ctx context.Context, p *platformv1alpha1.Platform) error {
	key := types.NamespacedName{Name: impersonateResourceName(p)}
	reads := r.directReads()
	held := false
	for _, obj := range []client.Object{&rbacv1.ClusterRoleBinding{}, &rbacv1.ClusterRole{}} {
		err := reads.Get(ctx, key, obj)
		if err == nil {
			held = true
			continue
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("read impersonate grant %s: %w", key.Name, err)
		}
	}
	if !held {
		return nil
	}
	return r.deleteOperatorImpersonateRBAC(ctx, p)
}
