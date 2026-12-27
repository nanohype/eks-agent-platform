/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

const attributedOperator = "alice@example.com"

// attributedScopingPlatform creates a Platform that declares attribution for
// one operator, edited by each function given, and registers cleanup of its
// tenant namespace and of the cluster-scoped impersonation objects named after it.
func attributedScopingPlatform(ctx context.Context, t *testing.T, edits ...func(*platformv1alpha1.Platform)) *platformv1alpha1.Platform {
	t.Helper()
	p := &platformv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: shortScopingName(t), Namespace: testNs},
		Spec: platformv1alpha1.PlatformSpec{
			Persona:     "generic",
			Tenant:      "acme",
			Budget:      platformv1alpha1.BudgetRef{Name: "x"},
			Identity:    platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}},
			Attribution: &platformv1alpha1.AttributionSpec{Operators: []string{attributedOperator}},
		},
	}
	for _, edit := range edits {
		edit(p)
	}
	mustCreate(ctx, t, p)
	name := impersonateName(p)
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controller.PlatformNamespace(p)}})
		_ = k8sClient.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}})
		_ = k8sClient.Delete(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}})
	})
	return p
}

// impersonateName restates the name the ClusterRole and ClusterRoleBinding
// share: the tenant namespace with an -impersonate suffix.
func impersonateName(p *platformv1alpha1.Platform) string {
	return controller.PlatformNamespace(p) + "-impersonate"
}

// roleNameFromARN returns the last path segment of an IAM role ARN.
func roleNameFromARN(arn string) string {
	return arn[strings.LastIndex(arn, "/")+1:]
}

// TestPlatformReconciler_AttributionGrantIsRevokedWhenRemoved drives one
// Platform through attribution declared, then removed, against the API server:
// the grant names the declared operator and binds tenant-runtime only, and
// removing the declaration revokes the grant and deletes the session role.
func TestPlatformReconciler_AttributionGrantIsRevokedWhenRemoved(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	iamFake := awsfake.NewIAM()
	r := newScopingReconciler(iamFake)
	p := attributedScopingPlatform(ctx, t)
	reconcileIAM(ctx, t, r, p)

	name := impersonateName(p)
	var cr rbacv1.ClusterRole
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &cr); err != nil {
		t.Fatalf("impersonate ClusterRole %s: %v", name, err)
	}
	if len(cr.Rules) != 1 || len(cr.Rules[0].ResourceNames) != 1 || cr.Rules[0].ResourceNames[0] != attributedOperator ||
		len(cr.Rules[0].Verbs) != 1 || cr.Rules[0].Verbs[0] != "impersonate" {
		t.Fatalf("ClusterRole rules = %+v, want impersonate on exactly %s", cr.Rules, attributedOperator)
	}
	var crb rbacv1.ClusterRoleBinding
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &crb); err != nil {
		t.Fatalf("impersonate ClusterRoleBinding %s: %v", name, err)
	}
	if len(crb.Subjects) != 1 || crb.Subjects[0].Name != "tenant-runtime" || crb.Subjects[0].Namespace != controller.PlatformNamespace(p) {
		t.Fatalf("ClusterRoleBinding subjects = %+v, want only %s/tenant-runtime", crb.Subjects, controller.PlatformNamespace(p))
	}
	sessionARN := getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn
	if sessionARN == "" {
		t.Fatal("status.sessionRoleArn is empty after a pass that declared attribution")
	}
	if !iamFake.HasRole(roleNameFromARN(sessionARN)) {
		t.Fatalf("session role %s was not minted", sessionARN)
	}

	stored := getPlatform(ctx, t, p.Namespace, p.Name)
	stored.Spec.Attribution = nil
	if err := k8sClient.Update(ctx, stored); err != nil {
		t.Fatalf("remove spec.attribution: %v", err)
	}
	reconcileIAM(ctx, t, r, p)

	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
		t.Errorf("ClusterRoleBinding %s survived the removal of attribution (err=%v), so tenant-runtime can still impersonate %s", name, err, attributedOperator)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRole{}); !apierrors.IsNotFound(err) {
		t.Errorf("ClusterRole %s survived the removal of attribution (err=%v)", name, err)
	}
	if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn; got != "" {
		t.Errorf("status.sessionRoleArn = %q after attribution was removed, want empty", got)
	}
	if iamFake.HasRole(roleNameFromARN(sessionARN)) {
		t.Errorf("session role %s survived the removal of attribution", sessionARN)
	}
}

// TestPlatformReconciler_AttributionGrantIsRevokedWithoutASessionRole drives
// attribution declared, then removed, through a reconciler with no IAM client.
// No session role is minted, so the grant's revocation cannot wait on one.
func TestPlatformReconciler_AttributionGrantIsRevokedWithoutASessionRole(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	p := attributedScopingPlatform(ctx, t)
	reconcileOnce(ctx, t, p)

	name := impersonateName(p)
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{}); err != nil {
		t.Fatalf("impersonate ClusterRoleBinding %s: %v", name, err)
	}
	if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn; got != "" {
		t.Fatalf("status.sessionRoleArn = %q with no IAM client, want empty", got)
	}

	stored := getPlatform(ctx, t, p.Namespace, p.Name)
	stored.Spec.Attribution = nil
	if err := k8sClient.Update(ctx, stored); err != nil {
		t.Fatalf("remove spec.attribution: %v", err)
	}
	reconcileOnce(ctx, t, p)

	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
		t.Errorf("ClusterRoleBinding %s survived the removal of attribution (err=%v), so tenant-runtime can still impersonate %s", name, err, attributedOperator)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, &rbacv1.ClusterRole{}); !apierrors.IsNotFound(err) {
		t.Errorf("ClusterRole %s survived the removal of attribution (err=%v)", name, err)
	}
}

// declareOperators edits the stored Platform's attribution to name exactly the
// operators given, or removes it when none is.
func declareOperators(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform, operators ...string) {
	t.Helper()
	edit(ctx, t, p, func(p *platformv1alpha1.Platform) {
		p.Spec.Attribution = nil
		if len(operators) > 0 {
			p.Spec.Attribution = &platformv1alpha1.AttributionSpec{Operators: operators}
		}
	})
}

// edit changes the stored Platform.
func edit(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform, change func(*platformv1alpha1.Platform)) {
	t.Helper()
	stored := getPlatform(ctx, t, p.Namespace, p.Name)
	change(stored)
	if err := k8sClient.Update(ctx, stored); err != nil {
		t.Fatalf("edit the Platform: %v", err)
	}
}

// grantIs returns an error unless tenant-runtime, and nothing else, may impersonate
// exactly the people given. With none given, neither half of the grant may be left.
func grantIs(ctx context.Context, p *platformv1alpha1.Platform, people ...string) error {
	type grant struct {
		Role     string
		Rules    []rbacv1.PolicyRule
		Binding  string
		Bound    rbacv1.RoleRef
		Subjects []rbacv1.Subject
	}
	name := impersonateName(p)
	var role rbacv1.ClusterRole
	var binding rbacv1.ClusterRoleBinding
	for _, obj := range []client.Object{&role, &binding} {
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, obj); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("read %T %s: %w", obj, name, err)
		}
	}
	got := grant{Role: role.Name, Rules: role.Rules, Binding: binding.Name, Bound: binding.RoleRef, Subjects: binding.Subjects}
	var want grant
	if len(people) > 0 {
		want = grant{
			Role:     name,
			Rules:    []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"users"}, Verbs: []string{"impersonate"}, ResourceNames: people}},
			Binding:  name,
			Bound:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "tenant-runtime", Namespace: controller.PlatformNamespace(p)}},
		}
	}
	if !equality.Semantic.DeepEqual(got, want) {
		return fmt.Errorf("the grant to impersonate %v is %+v, want %+v", people, got, want)
	}
	return nil
}

// pass runs one Reconcile and returns its error.
func pass(ctx context.Context, r *controller.PlatformReconciler, p *platformv1alpha1.Platform) error {
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)})
	return err
}

var (
	// errDenied is what IAM answers a call the operator's role does not allow.
	errDenied = &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized to perform the call"}
	// errRefused is what a call that refusingClient refuses returns.
	errRefused = errors.New("the API server refused the call")
)

// refusingClient is a client on the test API server that refuses the calls the
// function given picks out, named by verb: get, update, delete or status.
func refusingClient(t *testing.T, refuses func(verb string, obj client.Object) bool) client.Client {
	t.Helper()
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if refuses("get", obj) {
				return errRefused
			}
			return c.Get(ctx, key, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if refuses("update", obj) {
				return errRefused
			}
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if refuses("delete", obj) {
				return errRefused
			}
			return c.Delete(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if refuses(sub, obj) {
				return errRefused
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
}

// refuse picks out one verb on objects of type T for refusingClient.
func refuse[T client.Object](verb string) func(string, client.Object) bool {
	return func(got string, obj client.Object) bool {
		_, ok := obj.(T)
		return ok && got == verb
	}
}

// TestPlatformReconciler_AWithdrawalWaitsForNoOtherStep: a person taken off
// spec.attribution stops being impersonable on the next pass, though another step
// fails and ends it. A Kubernetes or an AWS call can fail for a reason that has
// nothing to do with attribution. A person the same edit adds does wait: the grant
// takes no one on until every step before it has passed.
func TestPlatformReconciler_AWithdrawalWaitsForNoOtherStep(t *testing.T) {
	const (
		bob      = "bob@example.com"
		carol    = "carol@example.com"
		mistyped = "arn:aws:iam::123456789012:policy/mistyped"
	)
	for _, tc := range []struct {
		name     string
		failStep func(context.Context, *testing.T, *controller.PlatformReconciler, *platformv1alpha1.Platform, *awsfake.IAM)
		// afterTheGrant is a step that fails once the pass has taken on the person
		// the edit adds.
		afterTheGrant bool
		// attributionOnly is a step that does not run once attribution is removed.
		attributionOnly bool
	}{
		{name: "the namespace cannot be read", failStep: func(_ context.Context, t *testing.T, r *controller.PlatformReconciler, _ *platformv1alpha1.Platform, _ *awsfake.IAM) {
			r.Client = refusingClient(t, refuse[*corev1.Namespace]("get"))
		}},
		{name: "the quota cannot be read", failStep: func(_ context.Context, t *testing.T, r *controller.PlatformReconciler, _ *platformv1alpha1.Platform, _ *awsfake.IAM) {
			r.Client = refusingClient(t, refuse[*corev1.ResourceQuota]("get"))
		}},
		{name: "the tenant role cannot be read", failStep: func(_ context.Context, _ *testing.T, _ *controller.PlatformReconciler, _ *platformv1alpha1.Platform, f *awsfake.IAM) {
			f.GetReturnsErr = errDenied
		}},
		{name: "an extra policy does not exist", failStep: func(ctx context.Context, t *testing.T, _ *controller.PlatformReconciler, p *platformv1alpha1.Platform, f *awsfake.IAM) {
			f.AttachReturnsErr[mistyped] = &smithy.GenericAPIError{Code: "NoSuchEntity", Message: "Policy " + mistyped + " does not exist or is not attachable."}
			edit(ctx, t, p, func(p *platformv1alpha1.Platform) { p.Spec.Identity.ExtraPolicyArns = []string{mistyped} })
		}},
		{name: "the session role's trust cannot be written", attributionOnly: true, failStep: func(_ context.Context, _ *testing.T, _ *controller.PlatformReconciler, _ *platformv1alpha1.Platform, f *awsfake.IAM) {
			f.UpdateAssumeErr = errDenied
		}},
		{name: "the status cannot be written", afterTheGrant: true, failStep: func(_ context.Context, t *testing.T, r *controller.PlatformReconciler, _ *platformv1alpha1.Platform, _ *awsfake.IAM) {
			r.Client = refusingClient(t, refuse[*platformv1alpha1.Platform]("status"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)
			f := awsfake.NewIAM()
			r := newScopingReconciler(f)
			p := attributedScopingPlatform(ctx, t)
			declareOperators(ctx, t, p, attributedOperator, bob)
			reconcileIAM(ctx, t, r, p)
			if err := grantIs(ctx, p, attributedOperator, bob); err != nil {
				t.Fatalf("before the edit: %v", err)
			}

			tc.failStep(ctx, t, r, p, f)
			declareOperators(ctx, t, p, attributedOperator, carol)
			if err := pass(ctx, r, p); err == nil {
				t.Fatal("the pass succeeded, so it does not show what a failing one leaves")
			}
			want := []string{attributedOperator}
			if tc.afterTheGrant {
				want = append(want, carol)
			}
			if err := grantIs(ctx, p, want...); err != nil {
				t.Errorf("%s was taken off spec.attribution and %s added: %v", bob, carol, err)
			}

			declareOperators(ctx, t, p)
			if err := pass(ctx, r, p); (err == nil) != tc.attributionOnly {
				t.Fatalf("the pass after attribution was removed returned %v, want an error: %t", err, !tc.attributionOnly)
			}
			if err := grantIs(ctx, p); err != nil {
				t.Errorf("spec.attribution was removed: %v", err)
			}
		})
	}
}

// TestPlatformReconciler_TheGrantFollowsTheVClusterTier: on the vcluster tier no
// one is impersonable until the virtual cluster is up, and a person taken off, or
// the whole declaration, is withdrawn though it is down again.
func TestPlatformReconciler_TheGrantFollowsTheVClusterTier(t *testing.T) {
	const bob = "bob@example.com"
	ctx := context.Background()
	ensureNs(ctx, t)
	r := newVClusterPlatformReconciler(newFakeVCluster())
	p := attributedScopingPlatform(ctx, t, func(p *platformv1alpha1.Platform) {
		p.Spec.Isolation = isolationVCluster
		p.Spec.Attribution.Operators = []string{attributedOperator, bob}
	})
	reconcileVCluster(ctx, t, r, p)
	if err := grantIs(ctx, p); err != nil {
		t.Errorf("before the virtual cluster is up: %v", err)
	}
	seedSyncedSA(ctx, t, p)
	seedVClusterKubeconfig(ctx, t, p)
	reconcileVCluster(ctx, t, r, p)
	if err := grantIs(ctx, p, attributedOperator, bob); err != nil {
		t.Fatalf("once the virtual cluster is up: %v", err)
	}

	kubeconfig := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "vc-vcluster", Namespace: controller.PlatformNamespace(p)}}
	if err := k8sClient.Delete(ctx, kubeconfig); err != nil {
		t.Fatalf("delete the virtual cluster's kubeconfig: %v", err)
	}
	for _, people := range [][]string{{attributedOperator}, nil} {
		declareOperators(ctx, t, p, people...)
		if err := pass(ctx, r, p); err != nil {
			t.Fatalf("the pass while the virtual cluster is down: %v", err)
		}
		if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.Phase; got != "Provisioning" {
			t.Fatalf("phase %s, so the pass does not show what one with the virtual cluster down leaves", got)
		}
		if err := grantIs(ctx, p, people...); err != nil {
			t.Errorf("spec.attribution names %v while the virtual cluster is down: %v", people, err)
		}
	}
}

// TestPlatformReconciler_ARefusedWithdrawalHoldsNothingElse: a withdrawal the API
// server refuses fails the pass, so the controller retries it, and the status does
// not report the edit as observed. The rest of the pass still runs: the network
// policies and the quota somebody deleted come back, and the model family the same
// edit drops is withdrawn, as is the session role once attribution is removed.
func TestPlatformReconciler_ARefusedWithdrawalHoldsNothingElse(t *testing.T) {
	const bob = "bob@example.com"
	for _, tc := range []struct {
		name     string
		refuses  func(string, client.Object) bool
		declared []string
	}{
		{"one person taken off", refuse[*rbacv1.ClusterRole]("update"), []string{attributedOperator}},
		{"attribution removed", refuse[*rbacv1.ClusterRoleBinding]("delete"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)
			f := awsfake.NewIAM()
			r := newScopingReconciler(f)
			p := attributedScopingPlatform(ctx, t, func(p *platformv1alpha1.Platform) {
				p.Spec.Attribution.Operators = []string{attributedOperator, bob}
				p.Spec.Identity.AllowedModelFamilies = []string{"anthropic", "meta"}
			})
			reconcileIAM(ctx, t, r, p)
			session := roleNameFromARN(getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn)

			inTenant := client.InNamespace(controller.PlatformNamespace(p))
			held := func() (policies, quotas int) {
				var ps networkingv1.NetworkPolicyList
				var qs corev1.ResourceQuotaList
				if err := errors.Join(k8sClient.List(ctx, &ps, inTenant), k8sClient.List(ctx, &qs, inTenant)); err != nil {
					t.Fatalf("list what holds the namespace: %v", err)
				}
				return len(ps.Items), len(qs.Items)
			}
			wantPolicies, wantQuotas := held()
			if err := errors.Join(
				k8sClient.DeleteAllOf(ctx, &networkingv1.NetworkPolicy{}, inTenant),
				k8sClient.DeleteAllOf(ctx, &corev1.ResourceQuota{}, inTenant),
			); err != nil {
				t.Fatalf("delete what holds the namespace: %v", err)
			}
			edit(ctx, t, p, func(p *platformv1alpha1.Platform) { p.Spec.Identity.AllowedModelFamilies = []string{"anthropic"} })
			declareOperators(ctx, t, p, tc.declared...)

			r.Client = refusingClient(t, tc.refuses)
			if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
				t.Errorf("the pass returned %v, want the refusal", err)
			}
			if policies, quotas := held(); policies != wantPolicies || quotas != wantQuotas || policies == 0 || quotas == 0 {
				t.Errorf("the pass left %d network policies and %d quotas, want %d and %d", policies, quotas, wantPolicies, wantQuotas)
			}
			if doc, _ := f.InlinePolicy(tenantRoleFor(p), scopingPolicyName); !strings.Contains(doc, "anthropic") || strings.Contains(doc, "meta") {
				t.Errorf("the tenant role's model scope still names the family the edit dropped: %s", doc)
			}
			if want := tc.declared != nil; f.HasRole(session) != want {
				t.Errorf("session role held: %t, want %t", !want, want)
			}
			if got := getPlatform(ctx, t, p.Namespace, p.Name); got.Status.ObservedGeneration == got.Generation {
				t.Error("the status reports the edit as observed while the grant still holds who it took off")
			}

			r.Client = k8sClient
			if err := pass(ctx, r, p); err != nil {
				t.Fatalf("the pass after the API server allows the write: %v", err)
			}
			if err := grantIs(ctx, p, tc.declared...); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestPlatformReconciler_TheGrantIsWithdrawnPastTheCache: the manager's cache can
// trail the operator's own last write. Someone taken off right after they were added
// is withdrawn though the cache does not show them on the grant yet, or does not
// show the grant at all.
func TestPlatformReconciler_TheGrantIsWithdrawnPastTheCache(t *testing.T) {
	const bob = "bob@example.com"
	for _, tc := range []struct {
		name string
		// cached is who the cache shows on the grant, held who is on it.
		cached, held []string
		withdraw     func(context.Context, *testing.T, *platformv1alpha1.Platform)
		want         []string
	}{
		{"a person added and taken off", []string{attributedOperator}, []string{attributedOperator, bob}, func(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
			declareOperators(ctx, t, p, attributedOperator)
		}, []string{attributedOperator}},
		{"attribution declared and removed", nil, []string{attributedOperator}, func(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
			declareOperators(ctx, t, p)
		}, nil},
		{"attribution declared and the Platform deleted", nil, []string{attributedOperator}, deletePlatform, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)
			r := newScopingReconciler(awsfake.NewIAM())
			p := attributedScopingPlatform(ctx, t)
			declareOperators(ctx, t, p, tc.cached...)
			reconcileIAM(ctx, t, r, p)
			cached := cachedGrant(ctx, t, p)
			declareOperators(ctx, t, p, tc.held...)
			reconcileIAM(ctx, t, r, p)
			if err := grantIs(ctx, p, tc.held...); err != nil {
				t.Fatalf("before the edit: %v", err)
			}

			r.Client, r.APIReader = cached, k8sClient
			tc.withdraw(ctx, t, p)
			if err := pass(ctx, r, p); err != nil {
				t.Fatalf("the pass behind the cache: %v", err)
			}
			if err := grantIs(ctx, p, tc.want...); err != nil {
				t.Error(err)
			}
		})
	}
}

// cachedGrant is a client on the test API server that goes on showing the
// Platform's grant as it is now, as a cache does until its watch catches up.
func cachedGrant(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) client.Client {
	t.Helper()
	key := types.NamespacedName{Name: impersonateName(p)}
	var role rbacv1.ClusterRole
	var binding rbacv1.ClusterRoleBinding
	roleErr, bindingErr := k8sClient.Get(ctx, key, &role), k8sClient.Get(ctx, key, &binding)
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			switch obj := obj.(type) {
			case *rbacv1.ClusterRole:
				role.DeepCopyInto(obj)
				return roleErr
			case *rbacv1.ClusterRoleBinding:
				binding.DeepCopyInto(obj)
				return bindingErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

// TestPlatformReconciler_TheGrantIsPutBack: what somebody else adds to the grant
// comes off on the next pass, for a Platform nobody edited and for one the
// kill-switch suspended. The people come off even on a pass that a step fails.
func TestPlatformReconciler_TheGrantIsPutBack(t *testing.T) {
	for _, tc := range []struct {
		phase string
		tags  []iamtypes.Tag
	}{
		{phase: "Ready"},
		{phase: "Suspended", tags: []iamtypes.Tag{{Key: aws.String("platform.nanohype.dev/suspended"), Value: aws.String("true")}}},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)
			f := awsfake.NewIAM()
			r := newScopingReconciler(f)
			p := attributedScopingPlatform(ctx, t)
			reconcileIAM(ctx, t, r, p)
			f.SeedRole(tenantRoleFor(p), f.RoleARN(tenantIAMPath, tenantRoleFor(p)), tc.tags...)
			reconcileIAM(ctx, t, r, p)
			if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.Phase; got != tc.phase {
				t.Fatalf("phase %s, want %s", got, tc.phase)
			}

			key := types.NamespacedName{Name: impersonateName(p)}
			var role rbacv1.ClusterRole
			var binding rbacv1.ClusterRoleBinding
			if err := errors.Join(k8sClient.Get(ctx, key, &role), k8sClient.Get(ctx, key, &binding)); err != nil {
				t.Fatalf("read the grant: %v", err)
			}
			role.Rules[0].ResourceNames = append(role.Rules[0].ResourceNames, "carol@example.com")
			role.Rules = append(role.Rules, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"groups"}, Verbs: []string{"impersonate"}, ResourceNames: []string{"on-call"}})
			binding.Subjects = append(binding.Subjects, rbacv1.Subject{Kind: "ServiceAccount", Name: "default", Namespace: testNs})
			if err := errors.Join(k8sClient.Update(ctx, &role), k8sClient.Update(ctx, &binding)); err != nil {
				t.Fatalf("add to the grant: %v", err)
			}

			r.Client = refusingClient(t, refuse[*corev1.ResourceQuota]("get"))
			if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
				t.Fatalf("the pass returned %v, want the refused quota", err)
			}
			if err := k8sClient.Get(ctx, key, &role); err != nil {
				t.Fatalf("read the grant: %v", err)
			}
			if len(role.Rules) != 1 || !slices.Equal(role.Rules[0].ResourceNames, []string{attributedOperator}) {
				t.Errorf("a pass that a step failed left tenant-runtime %+v, want %s alone", role.Rules, attributedOperator)
			}

			r.Client = k8sClient
			if err := pass(ctx, r, p); err != nil {
				t.Fatalf("the pass after the grant was edited: %v", err)
			}
			if err := grantIs(ctx, p, attributedOperator); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestPlatformReconciler_AGrantBoundToAnotherRoleFailsThePass: a binding cannot be
// pointed at another role, so one that somebody else created on a role of their own
// stays. The pass must say so: Ready would vouch for what tenant-runtime holds.
func TestPlatformReconciler_AGrantBoundToAnotherRoleFailsThePass(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	r := newScopingReconciler(awsfake.NewIAM())
	p := attributedScopingPlatform(ctx, t)
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: impersonateName(p)},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "tenant-runtime", Namespace: controller.PlatformNamespace(p)}},
	}
	mustCreate(ctx, t, binding)
	// The first pass takes the finalizer.
	if err := errors.Join(pass(ctx, r, p), pass(ctx, r, p)); err == nil {
		t.Error("the pass succeeded with tenant-runtime bound to a role the operator did not write")
	}
	if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.Phase; got == "Ready" {
		t.Error("the Platform reports Ready with tenant-runtime bound to a role the operator did not write")
	}
}

// TestPlatformReconciler_NoGrantWithoutAFinalizer: a Platform deleted without its
// finalizer gets no teardown, which would leave a grant for good. So no one is
// impersonable before the finalizer is in place.
func TestPlatformReconciler_NoGrantWithoutAFinalizer(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	r := newScopingReconciler(awsfake.NewIAM())
	r.Client = refusingClient(t, refuse[*platformv1alpha1.Platform]("update"))
	p := attributedScopingPlatform(ctx, t)
	for range 2 {
		if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
			t.Fatalf("the pass returned %v, want the refused finalizer", err)
		}
	}
	if err := grantIs(ctx, p); err != nil {
		t.Error(err)
	}
}

// TestPlatformReconciler_DeletionRevokesTheAttributionGrantFirst: deleting a
// Platform revokes the grant on the first pass, though the rest of the teardown is
// held: by an AWS call that fails, by a namespace that cannot be deleted, or on the
// vcluster tier by an object the syncer has not removed.
func TestPlatformReconciler_DeletionRevokesTheAttributionGrantFirst(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	t.Run("while IAM keeps the roles", func(t *testing.T) {
		f := awsfake.NewIAM()
		r := newScopingReconciler(f)
		p := attributedScopingPlatform(ctx, t)
		reconcileIAM(ctx, t, r, p)
		f.DeleteReturnsErr = errDenied
		revokedWhileHeld(ctx, t, r, p)
	})

	t.Run("while the namespace cannot be deleted", func(t *testing.T) {
		r := newScopingReconciler(awsfake.NewIAM())
		p := attributedScopingPlatform(ctx, t)
		reconcileIAM(ctx, t, r, p)
		r.Client = refusingClient(t, refuse[*corev1.Namespace]("delete"))
		revokedWhileHeld(ctx, t, r, p)
	})

	t.Run("while the vcluster drains", func(t *testing.T) {
		r := newVClusterPlatformReconciler(newFakeVCluster())
		p := attributedScopingPlatform(ctx, t, func(p *platformv1alpha1.Platform) { p.Spec.Isolation = isolationVCluster })
		reconcileVCluster(ctx, t, r, p)
		seedSyncedSA(ctx, t, p)
		seedVClusterKubeconfig(ctx, t, p)
		reconcileVCluster(ctx, t, r, p)
		revokedWhileHeld(ctx, t, r, p)
	})

	t.Run("though attribution was removed just before", func(t *testing.T) {
		r := newScopingReconciler(awsfake.NewIAM())
		p := attributedScopingPlatform(ctx, t)
		reconcileIAM(ctx, t, r, p)
		if err := grantIs(ctx, p, attributedOperator); err != nil {
			t.Fatalf("before the edit: %v", err)
		}
		declareOperators(ctx, t, p)
		deletePlatform(ctx, t, p)
		if err := pass(ctx, r, p); err != nil {
			t.Fatalf("the pass that deletes the Platform: %v", err)
		}
		if err := grantIs(ctx, p); err != nil {
			t.Error(err)
		}
	})
}

// deletePlatform deletes the stored Platform, which its finalizer holds.
func deletePlatform(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
	t.Helper()
	if err := k8sClient.Delete(ctx, p); err != nil {
		t.Fatalf("delete the Platform: %v", err)
	}
}

// revokedWhileHeld deletes the Platform, runs one pass, and checks that the pass
// revoked the grant and left the Platform's teardown unfinished.
func revokedWhileHeld(ctx context.Context, t *testing.T, r *controller.PlatformReconciler, p *platformv1alpha1.Platform) {
	t.Helper()
	if err := grantIs(ctx, p, attributedOperator); err != nil {
		t.Fatalf("before the Platform is deleted: %v", err)
	}
	deletePlatform(ctx, t, p)
	_ = pass(ctx, r, p)
	if got := getPlatform(ctx, t, p.Namespace, p.Name); len(got.Finalizers) == 0 {
		t.Fatal("the teardown finished, so it does not show what a held one leaves")
	}
	if err := grantIs(ctx, p); err != nil {
		t.Errorf("the Platform is being deleted: %v", err)
	}
}

// TestPlatformReconciler_ARefusedRevocationHoldsTheFinalizerAlone: on a deleted
// Platform, a revocation the API server refuses fails the pass and holds the
// finalizer, so the controller retries it. The rest of the teardown still runs: the
// namespace and the AWS roles go, and on the vcluster tier the virtual cluster.
func TestPlatformReconciler_ARefusedRevocationHoldsTheFinalizerAlone(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	refusing := refusingClient(t, refuse[*rbacv1.ClusterRoleBinding]("delete"))
	leaving := func(t *testing.T, obj client.Object) {
		t.Helper()
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); client.IgnoreNotFound(err) != nil {
			t.Fatalf("read %s: %v", obj.GetName(), err)
		} else if err == nil && obj.GetDeletionTimestamp().IsZero() {
			t.Errorf("%s is not being deleted", obj.GetName())
		}
	}

	t.Run("namespace tier", func(t *testing.T) {
		f := awsfake.NewIAM()
		r := newScopingReconciler(f)
		p := attributedScopingPlatform(ctx, t)
		reconcileIAM(ctx, t, r, p)
		session := roleNameFromARN(getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn)
		deletePlatform(ctx, t, p)

		r.Client = refusing
		if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
			t.Errorf("the pass returned %v, want the refusal", err)
		}
		if got := getPlatform(ctx, t, p.Namespace, p.Name); len(got.Finalizers) == 0 {
			t.Error("the finalizer went while the grant is held")
		}
		leaving(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controller.PlatformNamespace(p)}})
		for _, role := range []string{tenantRoleFor(p), session} {
			if f.HasRole(role) {
				t.Errorf("role %s waits on the revocation", role)
			}
		}

		r.Client = k8sClient
		if err := pass(ctx, r, p); err != nil {
			t.Fatalf("the pass after the API server allows the delete: %v", err)
		}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &platformv1alpha1.Platform{}); !apierrors.IsNotFound(err) {
			t.Errorf("the Platform is still there after its teardown: %v", err)
		}
		if err := grantIs(ctx, p); err != nil {
			t.Error(err)
		}
	})

	t.Run("vcluster tier", func(t *testing.T) {
		r := newVClusterPlatformReconciler(newFakeVCluster())
		p := attributedScopingPlatform(ctx, t, func(p *platformv1alpha1.Platform) { p.Spec.Isolation = isolationVCluster })
		reconcileVCluster(ctx, t, r, p)
		deletePlatform(ctx, t, p)
		r.Client = refusing
		_ = pass(ctx, r, p)
		app := &unstructured.Unstructured{}
		app.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"})
		app.SetNamespace("argocd")
		app.SetName(p.Name + "-vcluster")
		leaving(t, app)
	})
}
