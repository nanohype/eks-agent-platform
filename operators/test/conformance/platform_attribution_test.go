/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	stored := getPlatform(ctx, t, p.Namespace, p.Name)
	stored.Spec.Attribution = nil
	if len(operators) > 0 {
		stored.Spec.Attribution = &platformv1alpha1.AttributionSpec{Operators: operators}
	}
	if err := k8sClient.Update(ctx, stored); err != nil {
		t.Fatalf("edit spec.attribution: %v", err)
	}
}

// impersonable lists the people the Platform's pods may act as: those its
// ClusterRole names, while a binding grants it.
func impersonable(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) []string {
	t.Helper()
	key := types.NamespacedName{Name: impersonateName(p)}
	var people []string
	var cr rbacv1.ClusterRole
	for _, obj := range []client.Object{&rbacv1.ClusterRoleBinding{}, &cr} {
		if err := k8sClient.Get(ctx, key, obj); apierrors.IsNotFound(err) {
			return nil
		} else if err != nil {
			t.Fatalf("read %T %s: %v", obj, key.Name, err)
		}
	}
	for _, rule := range cr.Rules {
		people = append(people, rule.ResourceNames...)
	}
	return people
}

// pass runs one Reconcile and returns its error.
func pass(ctx context.Context, r *controller.PlatformReconciler, p *platformv1alpha1.Platform) error {
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)})
	return err
}

// errDenied is what IAM answers a call the operator's role does not allow.
var errDenied = &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized to perform the call"}

// refusingClient is a client on the test API server whose calls the functions given
// can refuse.
func refusingClient(t *testing.T, funcs interceptor.Funcs) client.Client {
	t.Helper()
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return interceptor.NewClient(live, funcs)
}

// TestPlatformReconciler_AttributionGrantIsSettledWhileAnotherStepFails: a person
// taken off spec.attribution stops being impersonable on the next pass, though
// another step fails and ends it. A Kubernetes or an AWS call can fail for a reason
// that has nothing to do with attribution.
func TestPlatformReconciler_AttributionGrantIsSettledWhileAnotherStepFails(t *testing.T) {
	const (
		bob      = "bob@example.com"
		mistyped = "arn:aws:iam::123456789012:policy/mistyped"
	)
	for _, tc := range []struct {
		name     string
		failStep func(context.Context, *testing.T, *controller.PlatformReconciler, *platformv1alpha1.Platform, *awsfake.IAM)
		// failsWithoutAttribution is false for a step that only attribution runs.
		failsWithoutAttribution bool
	}{
		{"the quota cannot be read", func(_ context.Context, t *testing.T, r *controller.PlatformReconciler, _ *platformv1alpha1.Platform, _ *awsfake.IAM) {
			r.Client = refusingClient(t, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.ResourceQuota); ok {
						return errors.New("the API server refused the read")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
		}, true},
		{"the tenant role cannot be read", func(_ context.Context, _ *testing.T, _ *controller.PlatformReconciler, _ *platformv1alpha1.Platform, f *awsfake.IAM) {
			f.GetReturnsErr = errDenied
		}, true},
		{"an extra policy does not exist", func(ctx context.Context, t *testing.T, _ *controller.PlatformReconciler, p *platformv1alpha1.Platform, f *awsfake.IAM) {
			f.AttachReturnsErr[mistyped] = &smithy.GenericAPIError{Code: "NoSuchEntity", Message: "Policy " + mistyped + " does not exist or is not attachable."}
			stored := getPlatform(ctx, t, p.Namespace, p.Name)
			stored.Spec.Identity.ExtraPolicyArns = []string{mistyped}
			if err := k8sClient.Update(ctx, stored); err != nil {
				t.Fatalf("declare the extra policy: %v", err)
			}
		}, true},
		{"the session role's trust cannot be written", func(_ context.Context, _ *testing.T, _ *controller.PlatformReconciler, _ *platformv1alpha1.Platform, f *awsfake.IAM) {
			f.UpdateAssumeErr = errDenied
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)
			f := awsfake.NewIAM()
			r := newScopingReconciler(f)
			p := attributedScopingPlatform(ctx, t)
			declareOperators(ctx, t, p, attributedOperator, bob)
			reconcileIAM(ctx, t, r, p)
			if got := impersonable(ctx, t, p); !slices.Equal(got, []string{attributedOperator, bob}) {
				t.Fatalf("tenant-runtime may impersonate %v, want both declared operators", got)
			}

			tc.failStep(ctx, t, r, p, f)
			declareOperators(ctx, t, p, attributedOperator)
			if err := pass(ctx, r, p); err == nil {
				t.Fatal("the pass succeeded, so it does not show what a failing one leaves")
			}
			if got := impersonable(ctx, t, p); !slices.Equal(got, []string{attributedOperator}) {
				t.Errorf("%s was taken off spec.attribution, and tenant-runtime may still impersonate %v", bob, got)
			}

			declareOperators(ctx, t, p)
			if err := pass(ctx, r, p); (err != nil) != tc.failsWithoutAttribution {
				t.Fatalf("the pass after attribution was removed returned %v, want an error: %t", err, tc.failsWithoutAttribution)
			}
			if got := impersonable(ctx, t, p); len(got) > 0 {
				t.Errorf("spec.attribution was removed, and tenant-runtime may still impersonate %v", got)
			}
		})
	}
}

// TestPlatformReconciler_DeletionRevokesTheAttributionGrantFirst: deleting a
// Platform revokes the grant on the first pass, while the rest of the teardown
// is held: by an AWS call that fails, or on the vcluster tier by an object the
// syncer has not removed.
func TestPlatformReconciler_DeletionRevokesTheAttributionGrantFirst(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	t.Run("while IAM keeps the roles", func(t *testing.T) {
		f := awsfake.NewIAM()
		r := newScopingReconciler(f)
		p := attributedScopingPlatform(ctx, t)
		reconcileIAM(ctx, t, r, p)
		session := roleNameFromARN(getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn)
		f.DeleteReturnsErr = errDenied
		revokedWhileHeld(ctx, t, r, p)

		f.DeleteReturnsErr = nil
		if err := pass(ctx, r, p); err != nil {
			t.Fatalf("the pass after IAM allows the deletes: %v", err)
		}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &platformv1alpha1.Platform{}); !apierrors.IsNotFound(err) {
			t.Errorf("the Platform is still there after its teardown: %v", err)
		}
		for _, role := range []string{tenantRoleFor(p), session} {
			if f.HasRole(role) {
				t.Errorf("role %s survived the Platform", role)
			}
		}
	})

	t.Run("while the vcluster drains", func(t *testing.T) {
		r := newVClusterPlatformReconciler(newFakeVCluster())
		p := attributedScopingPlatform(ctx, t, func(p *platformv1alpha1.Platform) { p.Spec.Isolation = isolationVCluster })
		reconcileVCluster(ctx, t, r, p)
		seedSyncedSA(ctx, t, p)
		revokedWhileHeld(ctx, t, r, p)
	})
}

// revokedWhileHeld deletes the Platform, runs one pass, and checks that the pass
// revoked the grant and left the Platform's teardown unfinished.
func revokedWhileHeld(ctx context.Context, t *testing.T, r *controller.PlatformReconciler, p *platformv1alpha1.Platform) {
	t.Helper()
	if got := impersonable(ctx, t, p); !slices.Equal(got, []string{attributedOperator}) {
		t.Fatalf("tenant-runtime may impersonate %v before the Platform is deleted, want [%s]", got, attributedOperator)
	}
	if err := k8sClient.Delete(ctx, p); err != nil {
		t.Fatalf("delete the Platform: %v", err)
	}
	_ = pass(ctx, r, p)
	if got := getPlatform(ctx, t, p.Namespace, p.Name); len(got.Finalizers) == 0 {
		t.Fatal("the teardown finished, so it does not show what a held one leaves")
	}
	if got := impersonable(ctx, t, p); len(got) > 0 {
		t.Errorf("the Platform is being deleted, and tenant-runtime may still impersonate %v", got)
	}
}

// TestPlatformReconciler_ARefusedRevocationFailsThePass: a revocation the API
// server refuses ends the pass with its error, so the controller retries it, and
// holds a deleted Platform's finalizer. A pass that reported success would leave
// the grant with nothing to retry it.
func TestPlatformReconciler_ARefusedRevocationFailsThePass(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)
	refused := errors.New("the API server refused the delete")
	refusing := refusingClient(t, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*rbacv1.ClusterRoleBinding); ok {
				return refused
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	for _, tc := range []struct {
		name     string
		withdraw func(*testing.T, *platformv1alpha1.Platform)
	}{
		{"attribution removed", func(t *testing.T, p *platformv1alpha1.Platform) { declareOperators(ctx, t, p) }},
		{"the Platform deleted", func(t *testing.T, p *platformv1alpha1.Platform) {
			if err := k8sClient.Delete(ctx, p); err != nil {
				t.Fatalf("delete the Platform: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newScopingReconciler(awsfake.NewIAM())
			p := attributedScopingPlatform(ctx, t)
			reconcileIAM(ctx, t, r, p)
			tc.withdraw(t, p)

			r.Client = refusing
			if err := pass(ctx, r, p); !errors.Is(err, refused) {
				t.Errorf("the pass returned %v, want the refused delete", err)
			}
			if got := getPlatform(ctx, t, p.Namespace, p.Name); len(got.Finalizers) == 0 {
				t.Error("the finalizer went while the grant is held")
			}

			r.Client = k8sClient
			if err := pass(ctx, r, p); err != nil {
				t.Fatalf("the pass after the API server allows the delete: %v", err)
			}
			if got := impersonable(ctx, t, p); len(got) > 0 {
				t.Errorf("tenant-runtime may still impersonate %v", got)
			}
		})
	}
}
