/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

func rbacTestClient(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add rbac scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).Build()
}

func TestEnsureOperatorImpersonateRBAC(t *testing.T) {
	cl := rbacTestClient(t)
	r := &PlatformReconciler{Client: cl}
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com", "bob@acme.com"}, nil)

	if err := r.ensureOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("ensureOperatorImpersonateRBAC: %v", err)
	}
	name := impersonateResourceName(p)

	var cr rbacv1.ClusterRole
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name}, &cr); err != nil {
		t.Fatalf("get ClusterRole: %v", err)
	}
	if len(cr.Rules) != 1 {
		t.Fatalf("rules: got %d want 1", len(cr.Rules))
	}
	rule := cr.Rules[0]
	if len(rule.Verbs) != 1 || rule.Verbs[0] != "impersonate" {
		t.Errorf("verbs: got %v want [impersonate]", rule.Verbs)
	}
	if len(rule.Resources) != 1 || rule.Resources[0] != "users" {
		t.Errorf("resources: got %v want [users]", rule.Resources)
	}
	wantOps := map[string]bool{"alice@acme.com": true, "bob@acme.com": true}
	if len(rule.ResourceNames) != len(wantOps) {
		t.Fatalf("resourceNames: got %v want %v", rule.ResourceNames, wantOps)
	}
	for _, op := range rule.ResourceNames {
		if !wantOps[op] {
			t.Errorf("unexpected resourceName %q (impersonation must be scoped to the named operators)", op)
		}
	}

	var crb rbacv1.ClusterRoleBinding
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name}, &crb); err != nil {
		t.Fatalf("get ClusterRoleBinding: %v", err)
	}
	if crb.RoleRef.Name != name || crb.RoleRef.Kind != "ClusterRole" {
		t.Errorf("roleRef: got %+v", crb.RoleRef)
	}
	if len(crb.Subjects) != 1 {
		t.Fatalf("subjects: got %d want 1", len(crb.Subjects))
	}
	sub := crb.Subjects[0]
	if sub.Kind != "ServiceAccount" || sub.Name != tenantSAName || sub.Namespace != PlatformNamespace(p) {
		t.Errorf("subject: got %+v want ServiceAccount %s/%s", sub, PlatformNamespace(p), tenantSAName)
	}
}

func TestEnsureOperatorImpersonateRBAC_UpdatesOperators(t *testing.T) {
	cl := rbacTestClient(t)
	r := &PlatformReconciler{Client: cl}
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)
	if err := r.ensureOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("first ensure: %v", err)
	}

	p.Spec.Attribution.Operators = []string{"carol@acme.com"}
	if err := r.ensureOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("second ensure: %v", err)
	}

	var cr rbacv1.ClusterRole
	if err := cl.Get(context.Background(), types.NamespacedName{Name: impersonateResourceName(p)}, &cr); err != nil {
		t.Fatalf("get ClusterRole: %v", err)
	}
	got := cr.Rules[0].ResourceNames
	if len(got) != 1 || got[0] != "carol@acme.com" {
		t.Errorf("resourceNames after operator change: got %v want [carol@acme.com]", got)
	}
}

// TestEnsureOperatorImpersonateRBAC_ReadsPastTheCache: the manager's cache can
// trail the withdrawal the same pass just wrote. Ensure works from what the API
// server holds, so its write is not refused as a second create.
func TestEnsureOperatorImpersonateRBAC_ReadsPastTheCache(t *testing.T) {
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)
	live := rbacTestClient(t)
	if err := (&PlatformReconciler{Client: live}).ensureOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	p.Spec.Attribution.Operators = []string{"alice@acme.com", "carol@acme.com"}
	r := &PlatformReconciler{Client: emptyCache{live}, APIReader: live}
	if err := r.ensureOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("ensure behind the cache: %v", err)
	}
	var cr rbacv1.ClusterRole
	if err := live.Get(context.Background(), types.NamespacedName{Name: impersonateResourceName(p)}, &cr); err != nil {
		t.Fatalf("get ClusterRole: %v", err)
	}
	if got := cr.Rules[0].ResourceNames; !slices.Equal(got, p.Spec.Attribution.Operators) {
		t.Errorf("resourceNames: got %v want %v", got, p.Spec.Attribution.Operators)
	}
}

// emptyCache is a client whose reads find nothing, as a cache's do before it has
// seen an object. Its writes reach the client it wraps.
type emptyCache struct{ client.Client }

func (emptyCache) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(rbacv1.Resource("clusterroles"), key.Name)
}

// TestWithdrawOperatorImpersonateRBAC: the grant keeps whoever is both on it and
// declared, and no one else: not a person the edit adds, not one whom only a rule
// somebody else wrote names. When that is no one, the role is left without a rule,
// since a rule that names no one covers everyone. Without attribution the grant goes.
func TestWithdrawOperatorImpersonateRBAC(t *testing.T) {
	const alice, bob, carol = "alice@acme.com", "bob@acme.com", "carol@acme.com"
	impersonate := func(resource string, names ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{resource}, Verbs: []string{"impersonate"}, ResourceNames: names}
	}
	for name, tc := range map[string]struct {
		held []rbacv1.PolicyRule
		// aggregates says that somebody else had the role gather its rules from others.
		aggregates bool
		declared   []string
		want       []rbacv1.PolicyRule
		writes     int
	}{
		"nothing changed":                          {held: []rbacv1.PolicyRule{impersonate("users", alice, bob)}, declared: []string{bob, alice}, want: []rbacv1.PolicyRule{impersonate("users", alice, bob)}},
		"one taken off":                            {held: []rbacv1.PolicyRule{impersonate("users", alice, bob)}, declared: []string{alice}, want: []rbacv1.PolicyRule{impersonate("users", alice)}, writes: 1},
		"one added":                                {held: []rbacv1.PolicyRule{impersonate("users", alice)}, declared: []string{alice, carol}, want: []rbacv1.PolicyRule{impersonate("users", alice)}},
		"one replaced":                             {held: []rbacv1.PolicyRule{impersonate("users", alice, bob)}, declared: []string{alice, carol}, want: []rbacv1.PolicyRule{impersonate("users", alice)}, writes: 1},
		"everyone replaced":                        {held: []rbacv1.PolicyRule{impersonate("users", bob)}, declared: []string{carol}, writes: 1},
		"everyone replaced before":                 {held: []rbacv1.PolicyRule{}, declared: []string{carol}},
		"attribution removed":                      {held: []rbacv1.PolicyRule{impersonate("users", alice)}, writes: 2},
		"a rule somebody else added":               {held: []rbacv1.PolicyRule{impersonate("users", alice), impersonate("groups", "on-call")}, declared: []string{alice}, want: []rbacv1.PolicyRule{impersonate("users", alice)}, writes: 1},
		"names that only resemble the declared":    {held: []rbacv1.PolicyRule{impersonate("users", alice+".au", bob, "Carol@acme.com")}, declared: []string{alice, bob + ".au", carol}, writes: 1},
		"declared people in two rules":             {held: []rbacv1.PolicyRule{impersonate("users", alice), impersonate("users", bob)}, declared: []string{alice, bob}, want: []rbacv1.PolicyRule{impersonate("users", alice, bob)}, writes: 1},
		"a rule that names no one":                 {held: []rbacv1.PolicyRule{impersonate("users")}, declared: []string{alice}, writes: 1},
		"rules gathered from other roles":          {held: []rbacv1.PolicyRule{impersonate("users", alice)}, aggregates: true, declared: []string{alice}, want: []rbacv1.PolicyRule{impersonate("users", alice)}, writes: 1},
		"no grant, attribution declared":           {declared: []string{alice}},
		"no grant, attribution was never declared": {},
		"the declared person in other rules alone": {
			held: []rbacv1.PolicyRule{
				impersonate("groups", alice),
				{APIGroups: []string{""}, Resources: []string{"users"}, Verbs: []string{"get"}, ResourceNames: []string{alice}},
				{APIGroups: []string{"apps"}, Resources: []string{"users"}, Verbs: []string{"impersonate"}, ResourceNames: []string{alice}},
				{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}, ResourceNames: []string{alice}},
			},
			declared: []string{alice}, writes: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := attributedPlatform("acme", "reliability", tc.declared, nil)
			if tc.declared == nil {
				p.Spec.Attribution = nil
			}
			key := types.NamespacedName{Name: impersonateResourceName(p)}
			labels := map[string]string{"left": "alone"}
			var seed []client.Object
			if tc.held != nil {
				role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Labels: labels}, Rules: tc.held}
				if tc.aggregates {
					role.AggregationRule = &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: labels}}}
				}
				seed = []client.Object{role, boundImpersonation(p)}
			}
			writes := 0
			live := writeCountingClient(t, &writes, nil, seed...)
			r := &PlatformReconciler{Client: emptyCache{live}, APIReader: live}

			if err := r.withdrawOperatorImpersonateRBAC(context.Background(), p); err != nil {
				t.Fatalf("withdrawOperatorImpersonateRBAC: %v", err)
			}
			if writes != tc.writes {
				t.Errorf("sent %d writes, want %d", writes, tc.writes)
			}
			var cr rbacv1.ClusterRole
			roleErr := live.Get(context.Background(), key, &cr)
			bindingErr := live.Get(context.Background(), key, &rbacv1.ClusterRoleBinding{})
			if tc.held == nil || tc.declared == nil {
				if !apierrors.IsNotFound(roleErr) || !apierrors.IsNotFound(bindingErr) {
					t.Errorf("the grant is not gone: ClusterRole %v (%+v), ClusterRoleBinding %v", roleErr, cr.Rules, bindingErr)
				}
				return
			}
			if roleErr != nil || bindingErr != nil {
				t.Fatalf("the grant is gone: ClusterRole %v, ClusterRoleBinding %v", roleErr, bindingErr)
			}
			if !equality.Semantic.DeepEqual(cr.Rules, tc.want) || cr.AggregationRule != nil {
				t.Errorf("the role holds %+v and gathers rules from %+v, want %+v and none", cr.Rules, cr.AggregationRule, tc.want)
			}
			// Labels carry the Platform's own settings, and one that is not a label
			// value would have the write refused.
			if !maps.Equal(cr.Labels, labels) {
				t.Errorf("labels: got %v want them left as %v", cr.Labels, labels)
			}
		})
	}
}

// boundImpersonation is the ClusterRoleBinding of a Platform's grant.
func boundImpersonation(p *platformv1alpha1.Platform) *rbacv1.ClusterRoleBinding {
	name := impersonateResourceName(p)
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "tenant-runtime", Namespace: PlatformNamespace(p)}},
	}
}

// TestWithdrawOperatorImpersonateRBAC_DeletesABindingSomebodyElseWrote: the binding
// goes when it binds to another role, whose rules nobody narrows, or binds anyone but
// tenant-runtime. The role is narrowed all the same.
func TestWithdrawOperatorImpersonateRBAC_DeletesABindingSomebodyElseWrote(t *testing.T) {
	const alice, bob = "alice@acme.com", "bob@acme.com"
	p := attributedPlatform("acme", "reliability", []string{alice}, nil)
	key := types.NamespacedName{Name: impersonateResourceName(p)}
	for name, tc := range map[string]struct {
		change func(*rbacv1.ClusterRoleBinding)
		stays  bool
	}{
		"the operator's own": {change: func(*rbacv1.ClusterRoleBinding) {}, stays: true},
		"other labels":       {change: func(b *rbacv1.ClusterRoleBinding) { b.Labels = map[string]string{"somebody": "else"} }, stays: true},
		"another role":       {change: func(b *rbacv1.ClusterRoleBinding) { b.RoleRef.Name = "cluster-admin" }},
		"another ServiceAccount too": {change: func(b *rbacv1.ClusterRoleBinding) {
			b.Subjects = append(b.Subjects, rbacv1.Subject{Kind: "ServiceAccount", Name: "default", Namespace: b.Subjects[0].Namespace})
		}},
		"tenant-runtime of another namespace": {change: func(b *rbacv1.ClusterRoleBinding) { b.Subjects[0].Namespace = "tenants-other" }},
		"a group": {change: func(b *rbacv1.ClusterRoleBinding) {
			b.Subjects[0] = rbacv1.Subject{Kind: "Group", Name: "system:authenticated"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			binding := boundImpersonation(p)
			tc.change(binding)
			role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: key.Name}, Rules: impersonateRules([]string{alice, bob})}
			writes := 0
			live := writeCountingClient(t, &writes, nil, role, binding)
			r := &PlatformReconciler{Client: emptyCache{live}, APIReader: live}
			if err := r.withdrawOperatorImpersonateRBAC(context.Background(), p); err != nil {
				t.Fatalf("withdrawOperatorImpersonateRBAC: %v", err)
			}
			if err := live.Get(context.Background(), key, &rbacv1.ClusterRoleBinding{}); (err == nil) != tc.stays || client.IgnoreNotFound(err) != nil {
				t.Errorf("read the binding: %v, want it to stay: %t", err, tc.stays)
			}
			var cr rbacv1.ClusterRole
			if err := live.Get(context.Background(), key, &cr); err != nil {
				t.Fatalf("read the role: %v", err)
			}
			if want := impersonateRules([]string{alice}); !equality.Semantic.DeepEqual(cr.Rules, want) {
				t.Errorf("the role holds %+v, want %+v", cr.Rules, want)
			}
		})
	}
}

// TestImpersonateRulesNameSomeone: a rule that names no one lets its holder act as
// everyone, so with no one to name there is no rule.
func TestImpersonateRulesNameSomeone(t *testing.T) {
	for _, none := range [][]string{nil, {}} {
		if got := impersonateRules(none); len(got) != 0 {
			t.Errorf("impersonateRules(%#v) = %+v, want no rule", none, got)
		}
	}
}

// TestWithdrawOperatorImpersonateRBAC_WhatItCannotDo: a failed read is returned,
// and stops neither the other half's withdrawal nor, without attribution, the
// deletes. A role that cannot be narrowed goes with its binding, whatever the reason,
// and only a grant that cannot be deleted either is reported.
func TestWithdrawOperatorImpersonateRBAC_WhatItCannotDo(t *testing.T) {
	const alice, bob = "alice@acme.com", "bob@acme.com"
	declared := attributedPlatform("acme", "reliability", []string{alice}, nil)
	removed := declared.DeepCopy()
	removed.Spec.Attribution = nil
	name := impersonateResourceName(declared)
	otherRole := func(b *rbacv1.ClusterRoleBinding) { b.RoleRef.Name = "cluster-admin" }
	for label, tc := range map[string]struct {
		platform *platformv1alpha1.Platform
		bind     func(*rbacv1.ClusterRoleBinding)
		refused  []string
		// says is what the error names. With none, there is no error.
		says []string
		// on is who is left on the grant.
		on []string
	}{
		"read the binding":                    {platform: declared, refused: []string{"get ClusterRoleBinding"}, says: []string{"read impersonate ClusterRoleBinding " + name}, on: []string{alice}},
		"read the role":                       {platform: declared, refused: []string{"get ClusterRole"}, says: []string{"read impersonate ClusterRole " + name}, on: []string{alice, bob}},
		"read the role, bound to another":     {platform: declared, bind: otherRole, refused: []string{"get ClusterRole"}, says: []string{"read impersonate ClusterRole " + name}},
		"delete the binding to another role":  {platform: declared, bind: otherRole, refused: []string{"delete ClusterRoleBinding"}, says: []string{"delete impersonate ClusterRoleBinding " + name}, on: []string{alice}},
		"narrow the role":                     {platform: declared, refused: []string{"update ClusterRole"}},
		"narrow the role, delete the binding": {platform: declared, refused: []string{"update ClusterRole", "delete ClusterRoleBinding"}, says: []string{"narrow impersonate ClusterRole " + name, "delete impersonate ClusterRoleBinding " + name}},
		"narrow the role, delete the role":    {platform: declared, refused: []string{"update ClusterRole", "delete ClusterRole"}, says: []string{"narrow impersonate ClusterRole " + name, "delete impersonate ClusterRole " + name}},
		"narrow the role, delete either":      {platform: declared, refused: []string{"update ClusterRole", "delete ClusterRole", "delete ClusterRoleBinding"}, says: []string{"narrow impersonate ClusterRole " + name}, on: []string{alice, bob}},
		"read the binding to revoke it":       {platform: removed, refused: []string{"get ClusterRoleBinding"}},
		"read the role to revoke it":          {platform: removed, refused: []string{"get ClusterRole"}},
		"read either to revoke it":            {platform: removed, refused: []string{"get ClusterRoleBinding", "get ClusterRole"}},
		"delete the binding to revoke it":     {platform: removed, refused: []string{"delete ClusterRoleBinding"}, says: []string{"delete impersonate ClusterRoleBinding " + name}},
		"delete the role to revoke it":        {platform: removed, refused: []string{"delete ClusterRole"}, says: []string{"delete impersonate ClusterRole " + name}},
		"delete either to revoke it":          {platform: removed, refused: []string{"delete ClusterRoleBinding", "delete ClusterRole"}, says: []string{"delete impersonate ClusterRoleBinding " + name, "delete impersonate ClusterRole " + name}, on: []string{alice, bob}},
	} {
		for reason, refusal := range map[string]error{
			"forbidden":        apierrors.NewForbidden(schema.GroupResource{Group: rbacv1.GroupName}, name, errors.New("not allowed")),
			"changed meantime": apierrors.NewConflict(schema.GroupResource{Group: rbacv1.GroupName}, name, errors.New("modified")),
			"server error":     apierrors.NewInternalError(errors.New("no answer")),
		} {
			t.Run(label+", "+reason, func(t *testing.T) {
				binding := boundImpersonation(declared)
				if tc.bind != nil {
					tc.bind(binding)
				}
				live := rbacTestClient(t)
				for _, obj := range []client.Object{
					&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: impersonateRules([]string{alice, bob})}, binding,
				} {
					if err := live.Create(context.Background(), obj); err != nil {
						t.Fatalf("write the grant: %v", err)
					}
				}
				r := &PlatformReconciler{Client: rbacRefusingClient{live, tc.refused, refusal}}

				err := r.withdrawOperatorImpersonateRBAC(context.Background(), tc.platform)
				if (err == nil) != (tc.says == nil) || (err != nil && !errors.Is(err, refusal)) {
					t.Fatalf("withdrawOperatorImpersonateRBAC: %v, want an error that says %q", err, tc.says)
				}
				for _, says := range tc.says {
					if !strings.Contains(err.Error(), says) {
						t.Errorf("the error %q does not say %q", err, says)
					}
				}
				var role rbacv1.ClusterRole
				key := types.NamespacedName{Name: name}
				roleErr, bindingErr := live.Get(context.Background(), key, &role), live.Get(context.Background(), key, &rbacv1.ClusterRoleBinding{})
				var on []string
				if roleErr == nil && bindingErr == nil && len(role.Rules) > 0 {
					on = role.Rules[0].ResourceNames
				}
				if !slices.Equal(on, tc.on) {
					t.Errorf("%v left on the grant, want %v", on, tc.on)
				}
			})
		}
	}
}

// rbacRefusingClient answers the calls it lists, each a verb and a kind, with its
// refusal.
type rbacRefusingClient struct {
	client.Client
	refused []string
	refusal error
}

func (c rbacRefusingClient) answer(verb string, obj client.Object) error {
	kind := "ClusterRole"
	if _, ok := obj.(*rbacv1.ClusterRoleBinding); ok {
		kind = "ClusterRoleBinding"
	}
	if slices.Contains(c.refused, verb+" "+kind) {
		return c.refusal
	}
	return nil
}

func (c rbacRefusingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.answer("get", obj); err != nil {
		return err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c rbacRefusingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := c.answer("update", obj); err != nil {
		return err
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c rbacRefusingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := c.answer("delete", obj); err != nil {
		return err
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestDeleteOperatorImpersonateRBAC(t *testing.T) {
	cl := rbacTestClient(t)
	r := &PlatformReconciler{Client: cl}
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)
	if err := r.ensureOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("ensure: %v", err)
	}

	if err := r.deleteOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("delete: %v", err)
	}
	name := impersonateResourceName(p)
	var cr rbacv1.ClusterRole
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name}, &cr); !apierrors.IsNotFound(err) {
		t.Errorf("ClusterRole should be gone: err=%v", err)
	}
	// Deleting again is a tolerated no-op.
	if err := r.deleteOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Errorf("second delete should be a no-op: %v", err)
	}
}

func TestEnsureOperatorImpersonateRBAC_WithoutAttributionCreatesNothing(t *testing.T) {
	cl := rbacTestClient(t)
	r := &PlatformReconciler{Client: cl}
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)
	p.Spec.Attribution = nil

	if err := r.ensureOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("ensureOperatorImpersonateRBAC: %v", err)
	}
	var crs rbacv1.ClusterRoleList
	if err := cl.List(context.Background(), &crs); err != nil {
		t.Fatalf("list ClusterRoles: %v", err)
	}
	var crbs rbacv1.ClusterRoleBindingList
	if err := cl.List(context.Background(), &crbs); err != nil {
		t.Fatalf("list ClusterRoleBindings: %v", err)
	}
	if len(crs.Items) != 0 || len(crbs.Items) != 0 {
		t.Errorf("a Platform without attribution got %d ClusterRoles and %d ClusterRoleBindings, want none",
			len(crs.Items), len(crbs.Items))
	}
}

// rbacFailingClient fails Create, Update and Delete of the named kind with a
// server error, and passes every other call through.
func rbacFailingClient(t *testing.T, failKind string, seed ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add rbac scheme: %v", err)
	}
	fail := func(obj client.Object) error {
		kind := ""
		switch obj.(type) {
		case *rbacv1.ClusterRole:
			kind = "ClusterRole"
		case *rbacv1.ClusterRoleBinding:
			kind = "ClusterRoleBinding"
		}
		if kind == failKind {
			return apierrors.NewInternalError(errors.New("injected " + kind + " write failure"))
		}
		return nil
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(seed...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := fail(obj); err != nil {
					return err
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if err := fail(obj); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if err := fail(obj); err != nil {
					return err
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
}

func TestEnsureOperatorImpersonateRBAC_ReturnsWriteFailures(t *testing.T) {
	for _, kind := range []string{"ClusterRole", "ClusterRoleBinding"} {
		t.Run(kind, func(t *testing.T) {
			r := &PlatformReconciler{Client: rbacFailingClient(t, kind)}
			p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)

			err := r.ensureOperatorImpersonateRBAC(context.Background(), p)
			if err == nil {
				t.Fatalf("a failed %s write returned nil, so the reconcile would report the grant in place", kind)
			}
			if !strings.Contains(err.Error(), "ensure impersonate "+kind+" ") {
				t.Errorf("error %q does not name the %s write that failed", err, kind)
			}
		})
	}
}

func TestDeleteOperatorImpersonateRBAC_ReturnsDeleteFailures(t *testing.T) {
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)
	name := impersonateResourceName(p)
	seed := func() []client.Object {
		return []client.Object{
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}},
		}
	}
	// Either half gone ends the grant, so a failed delete of one still sends the other.
	for kind, other := range map[string]client.Object{
		"ClusterRoleBinding": &rbacv1.ClusterRole{},
		"ClusterRole":        &rbacv1.ClusterRoleBinding{},
	} {
		t.Run(kind, func(t *testing.T) {
			r := &PlatformReconciler{Client: rbacFailingClient(t, kind, seed()...)}

			err := r.deleteOperatorImpersonateRBAC(context.Background(), p)
			if err == nil {
				t.Fatalf("a failed %s delete returned nil, so the finalizer would release with the grant still in place", kind)
			}
			if !strings.Contains(err.Error(), "delete impersonate "+kind+" ") {
				t.Errorf("error %q does not name the %s delete that failed", err, kind)
			}
			if err := r.Get(context.Background(), types.NamespacedName{Name: name}, other); !apierrors.IsNotFound(err) {
				t.Errorf("a failed %s delete left the grant's other half in place (err=%v)", kind, err)
			}
		})
	}
}

// writeCountingClient counts Create, Update and Delete calls and fails every Get
// with getErr when it is set.
func writeCountingClient(t *testing.T, writes *int, getErr error, seed ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add rbac scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(seed...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if getErr != nil {
					return getErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				*writes++
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				*writes++
				return c.Update(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				*writes++
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
}

func TestRevokeOperatorImpersonateRBAC_WithNoGrantSendsNoDelete(t *testing.T) {
	deletes := 0
	r := &PlatformReconciler{Client: writeCountingClient(t, &deletes, nil)}
	p := attributedPlatform("acme", "reliability", nil, nil)
	p.Spec.Attribution = nil

	if err := r.revokeOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("revokeOperatorImpersonateRBAC: %v", err)
	}
	if deletes != 0 {
		t.Errorf("sent %d deletes for a Platform that holds no grant, want 0", deletes)
	}
}

func TestRevokeOperatorImpersonateRBAC_RemovesAHeldGrant(t *testing.T) {
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)
	name := impersonateResourceName(p)
	cases := map[string][]client.Object{
		"role and binding": {
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}},
		},
		"role whose binding is gone": {
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
		},
		"binding whose role is gone": {
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}},
		},
	}
	for label, seed := range cases {
		t.Run(label, func(t *testing.T) {
			deletes := 0
			cl := writeCountingClient(t, &deletes, nil, seed...)
			r := &PlatformReconciler{Client: cl}

			if err := r.revokeOperatorImpersonateRBAC(context.Background(), p); err != nil {
				t.Fatalf("revokeOperatorImpersonateRBAC: %v", err)
			}
			if deletes == 0 {
				t.Fatal("sent no delete for a held grant")
			}
			if err := cl.Get(context.Background(), types.NamespacedName{Name: name}, &rbacv1.ClusterRole{}); !apierrors.IsNotFound(err) {
				t.Errorf("ClusterRole %s survived revocation (err=%v)", name, err)
			}
			if err := cl.Get(context.Background(), types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
				t.Errorf("ClusterRoleBinding %s survived revocation (err=%v)", name, err)
			}
		})
	}
}

// TestRevokeOperatorImpersonateRBAC_DeletesWhatItCannotRead: a half that cannot be
// read may be there, so both deletes go out. Only their outcome says whether a held
// grant is revoked.
func TestRevokeOperatorImpersonateRBAC_DeletesWhatItCannotRead(t *testing.T) {
	deletes := 0
	readErr := apierrors.NewInternalError(errors.New("injected read failure"))
	p := attributedPlatform("acme", "reliability", nil, nil)
	r := &PlatformReconciler{Client: writeCountingClient(t, &deletes, readErr)}

	if err := r.revokeOperatorImpersonateRBAC(context.Background(), p); err != nil {
		t.Fatalf("revokeOperatorImpersonateRBAC: %v", err)
	}
	if deletes != 2 {
		t.Errorf("sent %d deletes after a failed read, want both halves'", deletes)
	}
}
