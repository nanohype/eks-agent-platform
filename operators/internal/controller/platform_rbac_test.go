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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
// somebody else wrote names. When that is no one, the grant goes, since a rule that
// names no one covers everyone.
func TestWithdrawOperatorImpersonateRBAC(t *testing.T) {
	const alice, bob, carol = "alice@acme.com", "bob@acme.com", "carol@acme.com"
	impersonate := func(resource string, names ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{resource}, Verbs: []string{"impersonate"}, ResourceNames: names}
	}
	for name, tc := range map[string]struct {
		held     []rbacv1.PolicyRule
		declared []string
		want     []rbacv1.PolicyRule
		writes   int
	}{
		"nothing changed":                          {[]rbacv1.PolicyRule{impersonate("users", alice, bob)}, []string{bob, alice}, []rbacv1.PolicyRule{impersonate("users", alice, bob)}, 0},
		"one taken off":                            {[]rbacv1.PolicyRule{impersonate("users", alice, bob)}, []string{alice}, []rbacv1.PolicyRule{impersonate("users", alice)}, 1},
		"one added":                                {[]rbacv1.PolicyRule{impersonate("users", alice)}, []string{alice, carol}, []rbacv1.PolicyRule{impersonate("users", alice)}, 0},
		"one replaced":                             {[]rbacv1.PolicyRule{impersonate("users", alice, bob)}, []string{alice, carol}, []rbacv1.PolicyRule{impersonate("users", alice)}, 1},
		"everyone replaced":                        {[]rbacv1.PolicyRule{impersonate("users", bob)}, []string{carol}, nil, 2},
		"attribution removed":                      {[]rbacv1.PolicyRule{impersonate("users", alice)}, nil, nil, 2},
		"a rule somebody else added":               {[]rbacv1.PolicyRule{impersonate("users", alice), impersonate("groups", "on-call")}, []string{alice}, []rbacv1.PolicyRule{impersonate("users", alice)}, 1},
		"names that only resemble the declared":    {[]rbacv1.PolicyRule{impersonate("users", alice+".au", bob, "Carol@acme.com")}, []string{alice, bob + ".au", carol}, nil, 2},
		"declared people in two rules":             {[]rbacv1.PolicyRule{impersonate("users", alice), impersonate("users", bob)}, []string{alice, bob}, []rbacv1.PolicyRule{impersonate("users", alice, bob)}, 1},
		"a rule that names no one":                 {[]rbacv1.PolicyRule{impersonate("users")}, []string{alice}, nil, 2},
		"no grant, attribution declared":           {nil, []string{alice}, nil, 0},
		"no grant, attribution was never declared": {nil, nil, nil, 0},
		"the declared person in other rules alone": {
			[]rbacv1.PolicyRule{
				impersonate("groups", alice),
				{APIGroups: []string{""}, Resources: []string{"users"}, Verbs: []string{"get"}, ResourceNames: []string{alice}},
				{APIGroups: []string{"apps"}, Resources: []string{"users"}, Verbs: []string{"impersonate"}, ResourceNames: []string{alice}},
			},
			[]string{alice}, nil, 2,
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
				seed = []client.Object{
					&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Labels: labels}, Rules: tc.held},
					&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: key.Name}},
				}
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
			if tc.want == nil {
				if !apierrors.IsNotFound(roleErr) || !apierrors.IsNotFound(bindingErr) {
					t.Errorf("the grant is not gone: ClusterRole %v (%+v), ClusterRoleBinding %v", roleErr, cr.Rules, bindingErr)
				}
				return
			}
			if roleErr != nil || bindingErr != nil {
				t.Fatalf("the grant is gone: ClusterRole %v, ClusterRoleBinding %v", roleErr, bindingErr)
			}
			if !equality.Semantic.DeepEqual(cr.Rules, tc.want) {
				t.Errorf("rules: got %+v want %+v", cr.Rules, tc.want)
			}
			// Labels carry the Platform's own settings, and one that is not a label
			// value would have the write refused.
			if !maps.Equal(cr.Labels, labels) {
				t.Errorf("labels: got %v want them left as %v", cr.Labels, labels)
			}
		})
	}
}

func TestWithdrawOperatorImpersonateRBAC_ReturnsFailures(t *testing.T) {
	p := attributedPlatform("acme", "reliability", []string{"alice@acme.com"}, nil)
	held := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: impersonateResourceName(p)},
		Rules:      impersonateRules([]string{"alice@acme.com", "bob@acme.com"}),
	}
	writes := 0
	for name, cl := range map[string]client.Client{
		"read impersonate ClusterRole ":   writeCountingClient(t, &writes, apierrors.NewInternalError(errors.New("injected read failure")), held),
		"narrow impersonate ClusterRole ": rbacFailingClient(t, "ClusterRole", held),
	} {
		t.Run(name, func(t *testing.T) {
			err := (&PlatformReconciler{Client: cl}).withdrawOperatorImpersonateRBAC(context.Background(), p)
			if err == nil {
				t.Fatal("a failed call returned nil, so a person still on the grant could be reported withdrawn")
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("error %q does not name the call that failed", err)
			}
		})
	}
	if writes != 0 {
		t.Errorf("sent %d writes after a failed read, want 0", writes)
	}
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

func TestRevokeOperatorImpersonateRBAC_ReturnsReadFailures(t *testing.T) {
	deletes := 0
	readErr := apierrors.NewInternalError(errors.New("injected read failure"))
	r := &PlatformReconciler{Client: writeCountingClient(t, &deletes, readErr)}
	p := attributedPlatform("acme", "reliability", nil, nil)

	err := r.revokeOperatorImpersonateRBAC(context.Background(), p)
	if err == nil {
		t.Fatal("a failed read returned nil, so a held grant could be reported revoked")
	}
	if !strings.Contains(err.Error(), "read impersonate grant ") {
		t.Errorf("error %q does not name the read that failed", err)
	}
	if deletes != 0 {
		t.Errorf("sent %d deletes after a failed read, want 0", deletes)
	}
}
