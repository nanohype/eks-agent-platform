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
	"sigs.k8s.io/controller-runtime/pkg/log"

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
// else. With no one named there is no rule: a rule that names no one covers everyone.
func impersonateRules(operators []string) []rbacv1.PolicyRule {
	if len(operators) == 0 {
		return nil
	}
	return []rbacv1.PolicyRule{{
		APIGroups:     []string{""},
		Resources:     []string{"users"},
		Verbs:         []string{"impersonate"},
		ResourceNames: operators,
	}}
}

// impersonateBinding returns the two ends of the grant's ClusterRoleBinding: the
// ClusterRole the grant is written in, and tenant-runtime, which alone holds it.
func impersonateBinding(p *platformv1alpha1.Platform) (rbacv1.RoleRef, []rbacv1.Subject) {
	role := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: impersonateResourceName(p)}
	return role, []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: tenantSAName, Namespace: PlatformNamespace(p)}}
}

// impersonatesUsers reports whether a rule lets its holder act as the users it
// names, in the terms impersonateRules writes. Someone named in any other rule, one
// with a wildcard included, does not count as on the grant.
func impersonatesUsers(rule rbacv1.PolicyRule) bool {
	return slices.Contains(rule.APIGroups, "") &&
		slices.Contains(rule.Resources, "users") &&
		slices.Contains(rule.Verbs, "impersonate")
}

// withdrawOperatorImpersonateRBAC takes everyone off a Platform's impersonate
// grant whom spec.attribution does not name, and removes the grant once the Platform
// has no spec.attribution. It adds no one: ensureOperatorImpersonateRBAC does, and
// writes the rest of the grant.
//
// It writes nothing else the Platform declares, its labels included, so no other
// setting can have the write refused. And it reads past the manager's cache, which
// can trail the operator's own last write: a person added and at once taken off
// again would look never to have been on the grant.
func (r *PlatformReconciler) withdrawOperatorImpersonateRBAC(ctx context.Context, p *platformv1alpha1.Platform) error {
	if p.Spec.Attribution == nil {
		return r.revokeOperatorImpersonateRBAC(ctx, p)
	}
	return errors.Join(r.withdrawImpersonateBinding(ctx, p), r.narrowImpersonateRole(ctx, p))
}

// withdrawImpersonateBinding deletes the grant's ClusterRoleBinding when it binds
// anyone but tenant-runtime, or binds to another role than the one
// narrowImpersonateRole narrows. The API server lets no one point a binding at
// another role, so ensureOperatorImpersonateRBAC could not put that one right.
func (r *PlatformReconciler) withdrawImpersonateBinding(ctx context.Context, p *platformv1alpha1.Platform) error {
	name := impersonateResourceName(p)
	crb := &rbacv1.ClusterRoleBinding{}
	if err := r.directReads().Get(ctx, types.NamespacedName{Name: name}, crb); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read impersonate ClusterRoleBinding %s: %w", name, err)
	}
	role, holders := impersonateBinding(p)
	if crb.RoleRef == role && equality.Semantic.DeepEqual(crb.Subjects, holders) {
		return nil
	}
	if err := r.Delete(ctx, crb); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete impersonate ClusterRoleBinding %s, which somebody else wrote: %w", name, err)
	}
	return nil
}

// narrowImpersonateRole leaves on the grant's ClusterRole whoever is both on it and
// in spec.attribution. A role it cannot narrow goes, and the binding with it, for
// ensureOperatorImpersonateRBAC to write anew: the operator may delete a role that
// somebody else gave an aggregationRule, but not update it.
func (r *PlatformReconciler) narrowImpersonateRole(ctx context.Context, p *platformv1alpha1.Platform) error {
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
	rules := impersonateRules(kept)
	if cr.AggregationRule == nil && equality.Semantic.DeepEqual(cr.Rules, rules) {
		return nil
	}
	cr.Rules, cr.AggregationRule = rules, nil
	err := r.Update(ctx, cr)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("narrow impersonate ClusterRole %s: %w", name, err)
	if derr := r.deleteOperatorImpersonateRBAC(ctx, p); derr != nil {
		return errors.Join(err, derr)
	}
	log.FromContext(ctx).Error(err, "impersonate grant removed whole; the end of the pass writes it again")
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
		crb.RoleRef, crb.Subjects = impersonateBinding(p)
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

// revokeOperatorImpersonateRBAC removes a Platform's impersonate grant. It reads
// both halves first, past the manager's cache, so a Platform that never held the
// grant sends no delete. A half it cannot read may be there, and can still be
// deleted.
func (r *PlatformReconciler) revokeOperatorImpersonateRBAC(ctx context.Context, p *platformv1alpha1.Platform) error {
	key := types.NamespacedName{Name: impersonateResourceName(p)}
	for _, half := range []client.Object{&rbacv1.ClusterRoleBinding{}, &rbacv1.ClusterRole{}} {
		if err := r.directReads().Get(ctx, key, half); !apierrors.IsNotFound(err) {
			return r.deleteOperatorImpersonateRBAC(ctx, p)
		}
	}
	return nil
}
