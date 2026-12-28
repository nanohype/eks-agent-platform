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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/awsclients"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

const (
	attributedOperator = "alice@example.com"

	isolationNamespace = "namespace"
)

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
		Gathers  *rbacv1.AggregationRule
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
	got := grant{Role: role.Name, Rules: role.Rules, Gathers: role.AggregationRule, Binding: binding.Name, Bound: binding.RoleRef, Subjects: binding.Subjects}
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

// onGrant returns whom the two halves of the Platform's grant together let
// tenant-runtime act as. With either half gone, that is no one.
func onGrant(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) []string {
	t.Helper()
	key := types.NamespacedName{Name: impersonateName(p)}
	var role rbacv1.ClusterRole
	roleErr, bindingErr := k8sClient.Get(ctx, key, &role), k8sClient.Get(ctx, key, &rbacv1.ClusterRoleBinding{})
	if err := errors.Join(client.IgnoreNotFound(roleErr), client.IgnoreNotFound(bindingErr)); err != nil {
		t.Fatalf("read the grant: %v", err)
	}
	var people []string
	if roleErr == nil && bindingErr == nil {
		for _, rule := range role.Rules {
			people = append(people, rule.ResourceNames...)
		}
	}
	return people
}

// refuseGrantWrites refuses to narrow or to delete either half of a grant.
func refuseGrantWrites(verb string, obj runtime.Object) bool {
	switch obj.(type) {
	case *rbacv1.ClusterRole, *rbacv1.ClusterRoleBinding:
		return verb == "update" || verb == "delete"
	}
	return false
}

// pass runs one Reconcile and returns its error.
func pass(ctx context.Context, r *controller.PlatformReconciler, p *platformv1alpha1.Platform) error {
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)})
	return err
}

// logOf runs one Reconcile and returns what it logged.
func logOf(ctx context.Context, r *controller.PlatformReconciler, p *platformv1alpha1.Platform) string {
	var lines []string
	_ = pass(log.IntoContext(ctx, funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})), r, p)
	return strings.Join(lines, "\n")
}

var (
	// errDenied is what IAM answers a call the operator's role does not allow.
	errDenied = &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized to perform the call"}
	// errRefused is what the API server answers a call the operator's role does not
	// allow.
	errRefused = apierrors.NewForbidden(schema.GroupResource{}, "", errors.New("not allowed to make the call"))
)

// refusingClient is a client on the test API server that refuses the calls the
// function given picks out.
func refusingClient(t *testing.T, refuses func(verb string, obj runtime.Object) bool) client.Client {
	t.Helper()
	return answeringClient(t, func(verb string, obj runtime.Object) error {
		if refuses(verb, obj) {
			return errRefused
		}
		return nil
	})
}

// answeringClient is a client on the test API server that answers a call with the
// error the function given returns for it, and makes the call when that is nil. The
// verb is get, list, create, update, patch, delete or status.
func answeringClient(t *testing.T, answer func(verb string, obj runtime.Object) error) client.Client {
	t.Helper()
	live, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := answer("get", obj); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := answer("list", list); err != nil {
				return err
			}
			return c.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := answer("create", obj); err != nil {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := answer("update", obj); err != nil {
				return err
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := answer("patch", obj); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := answer("delete", obj); err != nil {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := answer(sub, obj); err != nil {
				return err
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
}

// attributedOn reconciles a Platform on the isolation tier given, with f as its IAM,
// until exactly the people given are on its grant.
func attributedOn(ctx context.Context, t *testing.T, tier string, f *awsfake.IAM, people ...string) (*controller.PlatformReconciler, *platformv1alpha1.Platform) {
	t.Helper()
	ensureNs(ctx, t)
	r := newScopingReconciler(f)
	p := attributedScopingPlatform(ctx, t, func(p *platformv1alpha1.Platform) { p.Spec.Isolation = tier })
	declareOperators(ctx, t, p, people...)
	if tier == isolationVCluster {
		tierReconciler := newVClusterPlatformReconciler(newFakeVCluster())
		r.VCluster, r.VClusterCfg = tierReconciler.VCluster, tierReconciler.VClusterCfg
		// The first pass takes the finalizer, and the second makes the namespace that
		// the virtual cluster then publishes its objects in.
		if err := errors.Join(pass(ctx, r, p), pass(ctx, r, p)); err != nil {
			t.Fatalf("install the virtual cluster: %v", err)
		}
		seedSyncedSA(ctx, t, p)
		seedVClusterKubeconfig(ctx, t, p)
	}
	reconcileIAM(ctx, t, r, p)
	if err := grantIs(ctx, p, people...); err != nil {
		t.Fatalf("before the edit: %v", err)
	}
	return r, p
}

// suspend has the next pass find the tenant role as the kill-switch leaves it.
func suspend(f *awsfake.IAM, p *platformv1alpha1.Platform) {
	f.SeedRole(tenantRoleFor(p), f.RoleARN(tenantIAMPath, tenantRoleFor(p)),
		iamtypes.Tag{Key: aws.String("platform.nanohype.dev/suspended"), Value: aws.String("true")},
		iamtypes.Tag{Key: aws.String("platform.nanohype.dev/suspended-reason"), Value: aws.String("budget-exceeded")})
}

// refuse picks out one verb on objects of type T.
func refuse[T client.Object](verb string) func(string, runtime.Object) bool {
	return func(got string, obj runtime.Object) bool {
		_, ok := obj.(T)
		return ok && got == verb
	}
}

// TestPlatformReconciler_AWithdrawalWaitsForNoOtherStep: a person taken off
// spec.attribution stops being impersonable on the next pass, though another step
// fails and ends it. A Kubernetes or an AWS call can fail for a reason that has
// nothing to do with attribution. A person the same edit adds does wait: the grant
// takes no one on until every step before it has passed. Both isolation tiers do the
// same.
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
		{name: "the bucket policy cannot be read", failStep: func(_ context.Context, _ *testing.T, r *controller.PlatformReconciler, _ *platformv1alpha1.Platform, _ *awsfake.IAM) {
			r.S3, r.AWSCfg.ArtifactsBucketName = deniedS3{}, "artifacts"
		}},
		{name: "the session role's trust cannot be written", attributionOnly: true, failStep: func(_ context.Context, _ *testing.T, _ *controller.PlatformReconciler, _ *platformv1alpha1.Platform, f *awsfake.IAM) {
			f.UpdateAssumeErr = errDenied
		}},
		{name: "the status that ends the pass cannot be written", afterTheGrant: true, failStep: func(_ context.Context, t *testing.T, r *controller.PlatformReconciler, _ *platformv1alpha1.Platform, _ *awsfake.IAM) {
			r.Client = refusingClient(t, func(verb string, obj runtime.Object) bool {
				p, ok := obj.(*platformv1alpha1.Platform)
				return ok && verb == "status" && p.Status.ObservedGeneration == p.Generation
			})
		}},
	} {
		for _, tier := range []string{isolationNamespace, isolationVCluster} {
			t.Run(tier+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				f := awsfake.NewIAM()
				r, p := attributedOn(ctx, t, tier, f, attributedOperator, bob)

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
}

// deniedS3 refuses to read the bucket policy.
type deniedS3 struct{ awsclients.S3 }

func (deniedS3) GetBucketPolicy(context.Context, *s3.GetBucketPolicyInput, ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error) {
	return nil, errDenied
}

// TestPlatformReconciler_WhicheverCallFails edits who is on spec.attribution and has
// the API server refuse one call of the pass that follows. It does so for each call
// the pass makes but the first, which reads the Platform. Whichever it is, whoever
// the edit takes off is off by the end of the pass, and whoever it adds is not on when
// the refusal ended the pass before the grant. A pass that returns no error has left the
// grant as declared, and one that could not see who was on it returns the refusal.
func TestPlatformReconciler_WhicheverCallFails(t *testing.T) {
	const bob, carol = "bob@example.com", "carol@example.com"
	both := []string{attributedOperator, bob}
	for _, tc := range []struct {
		name, tier string
		suspended  bool
		from, to   []string
	}{
		{"one replaced", isolationNamespace, false, both, []string{attributedOperator, carol}},
		{"one replaced, vcluster tier", isolationVCluster, false, both, []string{attributedOperator, carol}},
		{"one replaced, suspended", isolationNamespace, true, both, []string{attributedOperator, carol}},
		{"everyone replaced", isolationNamespace, false, []string{bob}, []string{carol}},
		{"attribution removed", isolationNamespace, false, both, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := awsfake.NewIAM()
			r, p := attributedOn(ctx, t, tc.tier, f, tc.from...)
			if tc.suspended {
				suspend(f, p)
			}
			// refusing makes the edit, refuses the call at that place in the pass, and
			// returns every call the pass made.
			refusing := func(place int) ([]string, error) {
				t.Helper()
				r.Client = k8sClient
				declareOperators(ctx, t, p, tc.from...)
				reconcileIAM(ctx, t, r, p)
				declareOperators(ctx, t, p, tc.to...)
				var calls []string
				r.Client = refusingClient(t, func(verb string, obj runtime.Object) bool {
					gvk, err := apiutil.GVKForObject(obj, scheme)
					if err != nil {
						t.Fatalf("name the kind of %T: %v", obj, err)
					}
					calls = append(calls, verb+" "+gvk.Kind)
					return len(calls) == place+1
				})
				err := pass(ctx, r, p)
				return calls, err
			}

			calls, err := refusing(-1)
			if err := errors.Join(err, grantIs(ctx, p, tc.to...)); err != nil {
				t.Fatalf("with no call refused: %v", err)
			}
			// A pass reads the grant twice: to withdraw, and then to grant. Each time it
			// goes on to what it writes.
			withdrawal := []string{"get ClusterRoleBinding", "get ClusterRole", "update ClusterRole"}
			grants := len(calls)
			if tc.to == nil {
				withdrawal = []string{"get ClusterRoleBinding", "delete ClusterRoleBinding", "delete ClusterRole"}
			} else {
				for i, call := range calls {
					if call == "get ClusterRole" {
						grants = i
					}
				}
			}
			withdraws := slices.Index(calls, withdrawal[0])
			settled := withdraws + len(withdrawal)
			if calls[0] != "get Platform" || !slices.Equal(calls[withdraws:min(settled, len(calls))], withdrawal) || grants < settled {
				t.Fatalf("a pass made the calls %q, want the Platform read, the withdrawal %q, the steps and the grant", calls, withdrawal)
			}
			if tc.to != nil && (slices.Contains(calls, "create ClusterRoleBinding") || slices.Contains(calls, "update ClusterRoleBinding") || slices.Contains(calls, "delete ClusterRoleBinding")) {
				t.Errorf("a pass made the calls %q, though the edit changes nothing in the binding", calls)
			}

			for place, call := range calls {
				if place == 0 {
					continue
				}
				made, err := refusing(place)
				if len(made) <= place || made[place] != call {
					t.Fatalf("call %d of a pass is %q, and with it refused the pass made %q", place, call, made)
				}
				// The operator answers a role it may not narrow, and with no one declared
				// a half it may not read, by deleting the grant.
				deletes := call == "update ClusterRole" || (tc.to == nil && strings.HasPrefix(call, "get "))
				if place >= withdraws && place < settled && !deletes && !errors.Is(err, errRefused) {
					t.Errorf("the withdrawal's %q was refused and the pass returned %v", call, err)
				}
				if err == nil {
					if err := grantIs(ctx, p, tc.to...); err != nil {
						t.Errorf("call %d, %q, was refused, and the pass returned no error: %v", place, call, err)
					}
				}
				for _, person := range onGrant(ctx, t, p) {
					if !slices.Contains(tc.to, person) {
						t.Errorf("call %d, %q, was refused and %s is still on the grant", place, call, person)
					}
					if err != nil && place >= settled && place < grants && !slices.Contains(tc.from, person) {
						t.Errorf("call %d, %q, was refused and ended the pass before the grant, and %s is on it", place, call, person)
					}
				}
			}
		})
	}
}

// TestPlatformReconciler_AFailingStepLetsNoOneOn: while a step fails the grant takes
// on no one, on a Platform that has none yet or when an edit replaces everyone on it.
// Nor does it keep whom an earlier Platform of the same name left there.
func TestPlatformReconciler_AFailingStepLetsNoOneOn(t *testing.T) {
	const bob = "bob@example.com"
	for _, tc := range []struct {
		name string
		held []string
		next func(context.Context, *testing.T, *platformv1alpha1.Platform)
	}{
		{"attribution declared", nil, func(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
			declareOperators(ctx, t, p, attributedOperator)
		}},
		{"everyone replaced", []string{bob}, func(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
			declareOperators(ctx, t, p, attributedOperator)
		}},
		{"an earlier Platform's grant", []string{bob}, func(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform) {
			// Deleted without its finalizer, a Platform gets no teardown.
			edit(ctx, t, p, func(p *platformv1alpha1.Platform) { p.Finalizers = nil })
			deletePlatform(ctx, t, p)
			attributedScopingPlatform(ctx, t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, p := attributedOn(ctx, t, isolationNamespace, awsfake.NewIAM(), tc.held...)
			tc.next(ctx, t, p)
			r.Client = refusingClient(t, refuse[*corev1.ResourceQuota]("get"))
			// The first pass of a new Platform takes the finalizer.
			_ = pass(ctx, r, p)
			if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
				t.Fatalf("the pass returned %v, want the refused quota", err)
			}
			if people := onGrant(ctx, t, p); len(people) != 0 {
				t.Errorf("%v on the grant, want no one", people)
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

// TestPlatformReconciler_AWithdrawalRefusedWhileTheVClusterTierWaits: on the vcluster
// tier a pass can end before the tenant role is reconciled: while the virtual cluster is
// down, without Argo CD, or on an operator that cannot reach it. Whom the edit takes off
// comes off on such a pass too, and whom it adds waits. If the API server refuses
// the withdrawal there, the log says so, the status does not report the edit as
// observed, and the next pass tries again.
func TestPlatformReconciler_AWithdrawalRefusedWhileTheVClusterTierWaits(t *testing.T) {
	const bob, carol = "bob@example.com", "carol@example.com"
	for _, tc := range []struct {
		name string
		wait func(context.Context, *testing.T, *controller.PlatformReconciler, *platformv1alpha1.Platform)
		// answer is what the API server answers a call while the tier waits.
		answer func(obj runtime.Object) error
	}{
		{name: "the virtual cluster is down", wait: func(ctx context.Context, t *testing.T, _ *controller.PlatformReconciler, p *platformv1alpha1.Platform) {
			if err := k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "vc-vcluster", Namespace: controller.PlatformNamespace(p)}}); err != nil {
				t.Fatalf("delete the virtual cluster's kubeconfig: %v", err)
			}
		}},
		{name: "Argo CD is not installed", answer: func(obj runtime.Object) error {
			if gvk := obj.GetObjectKind().GroupVersionKind(); gvk.Group == "argoproj.io" {
				return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
			}
			return nil
		}},
		{name: "the operator has no vcluster client", wait: func(_ context.Context, _ *testing.T, r *controller.PlatformReconciler, _ *platformv1alpha1.Platform) {
			r.VCluster = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, p := attributedOn(ctx, t, isolationVCluster, awsfake.NewIAM(), attributedOperator, bob)
			if tc.wait != nil {
				tc.wait(ctx, t, r, p)
			}
			waiting := func(refuses func(string, runtime.Object) bool) client.Client {
				return answeringClient(t, func(verb string, obj runtime.Object) error {
					if refuses(verb, obj) {
						return errRefused
					}
					if tc.answer != nil {
						return tc.answer(obj)
					}
					return nil
				})
			}
			declareOperators(ctx, t, p, attributedOperator, carol)

			r.Client = waiting(refuseGrantWrites)
			logged := logOf(ctx, r, p)
			got := getPlatform(ctx, t, p.Namespace, p.Name)
			if got.Status.Phase == "Ready" {
				t.Fatal("the Platform is Ready, so the pass does not show what one that waits leaves")
			}
			if got.Status.ObservedGeneration == got.Generation {
				t.Errorf("the status reports the edit as observed while %s is on the grant", bob)
			}
			if !strings.Contains(logged, errRefused.Error()) {
				t.Errorf("the log does not say that the withdrawal was refused: %q", logged)
			}
			// Each write of the status starts another pass, so one that finds nothing new
			// must write nothing: the tier's own interval is what brings the next.
			_ = pass(ctx, r, p)
			if again := getPlatform(ctx, t, p.Namespace, p.Name); again.ResourceVersion != got.ResourceVersion {
				t.Errorf("a second pass while the tier waits wrote the status again: %+v, was %+v", again.Status, got.Status)
			}

			r.Client = waiting(func(string, runtime.Object) bool { return false })
			_ = pass(ctx, r, p)
			if err := grantIs(ctx, p, attributedOperator); err != nil {
				t.Error(err)
			}
		})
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
		declared []string
	}{
		{"one person taken off", []string{attributedOperator}},
		{"everyone replaced", []string{"carol@example.com"}},
		{"attribution removed", nil},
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

			r.Client = refusingClient(t, refuseGrantWrites)
			if logged := logOf(ctx, r, p); !strings.Contains(logged, "withdrawOperatorImpersonateRBAC failed") {
				t.Errorf("the log does not say that the withdrawal was refused: %s", logged)
			}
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

// TestPlatformReconciler_ASuspensionIsReportedThoughAStepFails: a Platform whose role
// carries the kill-switch tag says it is Suspended though a later step of the pass
// fails, and goes on saying so through an edit: its fleets, sandbox pools and sessions
// stop on that phase alone. The edit is not reported as observed. A pass that goes on
// failing writes the status no more, since each write starts another pass.
func TestPlatformReconciler_ASuspensionIsReportedThoughAStepFails(t *testing.T) {
	const bob = "bob@example.com"
	for _, tc := range []struct {
		name string
		to   []string
		fail func(*testing.T, *controller.PlatformReconciler, *awsfake.IAM)
	}{
		{"nobody comes off the grant", []string{attributedOperator}, func(t *testing.T, r *controller.PlatformReconciler, _ *awsfake.IAM) {
			r.Client = refusingClient(t, refuseGrantWrites)
		}},
		{"nobody comes onto the grant", []string{attributedOperator, bob, "carol@example.com"}, func(t *testing.T, r *controller.PlatformReconciler, _ *awsfake.IAM) {
			r.Client = refusingClient(t, refuseGrantWrites)
		}},
		{"the grant does not go with attribution", nil, func(t *testing.T, r *controller.PlatformReconciler, _ *awsfake.IAM) {
			r.Client = refusingClient(t, refuseGrantWrites)
		}},
		{"the session role's trust cannot be written", []string{attributedOperator}, func(_ *testing.T, _ *controller.PlatformReconciler, f *awsfake.IAM) {
			f.UpdateAssumeErr = errDenied
		}},
	} {
		for _, taggedFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, tagged before the edit: %t", tc.name, taggedFirst), func(t *testing.T) {
				ctx := context.Background()
				f := awsfake.NewIAM()
				r, p := attributedOn(ctx, t, isolationNamespace, f, attributedOperator, bob)
				suspend(f, p)
				if taggedFirst {
					reconcileIAM(ctx, t, r, p)
				}
				declareOperators(ctx, t, p, tc.to...)
				edited := getPlatform(ctx, t, p.Namespace, p.Name)

				tc.fail(t, r, f)
				if err := pass(ctx, r, p); err == nil {
					t.Fatal("the pass succeeded, so it does not show what a failing one reports")
				}
				got := getPlatform(ctx, t, p.Namespace, p.Name)
				if got.Status.Phase != "Suspended" || got.Status.SuspendedAt == nil || got.Status.SuspendedReason != "budget-exceeded" ||
					!meta.IsStatusConditionTrue(got.Status.Conditions, "Suspended") {
					t.Errorf("the status is %+v, want it to say that the Platform is suspended, since when and why", got.Status)
				}
				if got.Status.ObservedGeneration == got.Generation {
					t.Error("the status reports the edit as observed, though the pass failed")
				}
				if taggedFirst && got.ResourceVersion != edited.ResourceVersion {
					t.Error("the pass wrote the status of a Platform that was Suspended already")
				}
				if err := pass(ctx, r, p); err == nil {
					t.Fatal("the second pass succeeded")
				}
				if again := getPlatform(ctx, t, p.Namespace, p.Name); again.ResourceVersion != got.ResourceVersion {
					t.Errorf("the second failing pass wrote the status again: %+v, was %+v", again.Status, got.Status)
				}
			})
		}
	}
}

// TestPlatformReconciler_ARefusedEarlyReportHoldsNothing: a refused write of the status
// that reports a suspension as soon as the tag is read does not end the pass, whose
// closing write reports it.
func TestPlatformReconciler_ARefusedEarlyReportHoldsNothing(t *testing.T) {
	ctx := context.Background()
	f := awsfake.NewIAM()
	r, p := attributedOn(ctx, t, isolationNamespace, f, attributedOperator)
	suspend(f, p)
	declareOperators(ctx, t, p)
	refused := 0
	r.Client = refusingClient(t, func(verb string, obj runtime.Object) bool {
		p, ok := obj.(*platformv1alpha1.Platform)
		if !ok || verb != "status" || p.Status.Phase != "Suspended" || p.Status.ObservedGeneration == p.Generation {
			return false
		}
		refused++
		return true
	})
	if err := pass(ctx, r, p); err != nil || refused != 1 {
		t.Fatalf("the pass returned %v after %d refused reports, want it to go on after one", err, refused)
	}
	if got := getPlatform(ctx, t, p.Namespace, p.Name); got.Status.Phase != "Suspended" || got.Status.ObservedGeneration != got.Generation {
		t.Errorf("the pass ended with the status %+v, want Suspended and the edit observed", got.Status)
	}
}

// TestPlatformReconciler_ALeftOverGrantGoes: a grant that somebody writes, or an
// operator stopped halfway leaves, for a Platform with no spec.attribution goes on the
// next pass, though nobody has edited the Platform since. While the API server refuses
// that, every pass fails.
func TestPlatformReconciler_ALeftOverGrantGoes(t *testing.T) {
	ctx := context.Background()
	r, p := attributedOn(ctx, t, isolationNamespace, awsfake.NewIAM())
	name := impersonateName(p)
	mustCreate(ctx, t, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"users"}, Verbs: []string{"impersonate"}, ResourceNames: []string{attributedOperator}}},
	})
	mustCreate(ctx, t, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "tenant-runtime", Namespace: controller.PlatformNamespace(p)}},
	})
	r.Client = refusingClient(t, refuseGrantWrites)
	if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
		t.Errorf("the pass returned %v while the grant is held, want the refusal", err)
	}
	r.Client = k8sClient
	if err := errors.Join(pass(ctx, r, p), grantIs(ctx, p)); err != nil {
		t.Error(err)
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

// TestPlatformReconciler_ReadsTheGrantFromTheAPIServer: the reconciler the operator
// sets up reads the grant through the manager's uncached reader. The other tests here
// build theirs on a client that has no cache to read past.
func TestPlatformReconciler_ReadsTheGrantFromTheAPIServer(t *testing.T) {
	mgr, err := ctrl.NewManager(cfg, manager.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		// TestSetupWithManager_RegistersEveryReconciler registers this name too.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	r := &controller.PlatformReconciler{Client: mgr.GetClient(), Scheme: scheme}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	if r.APIReader != mgr.GetAPIReader() {
		t.Errorf("APIReader = %v after SetupWithManager, want the manager's API reader", r.APIReader)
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
// kill-switch suspended. It comes off even on a pass that a step fails.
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
			if err := k8sClient.Get(ctx, key, &binding); !apierrors.IsNotFound(err) {
				t.Errorf("a pass that a step failed left the grant bound to %+v (err=%v)", binding.Subjects, err)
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

// TestPlatformReconciler_AGrantBoundToAnotherRoleIsWrittenAnew: a binding cannot be
// pointed at another role, so one that somebody made anew on a role of their own is
// deleted, before the steps that can fail. Whom the edit takes off comes off with it,
// though the other role still names them, and the end of a pass writes the binding again.
func TestPlatformReconciler_AGrantBoundToAnotherRoleIsWrittenAnew(t *testing.T) {
	const bob = "bob@example.com"
	ctx := context.Background()
	r, p := attributedOn(ctx, t, isolationNamespace, awsfake.NewIAM(), attributedOperator, bob)
	key := types.NamespacedName{Name: impersonateName(p)}
	var role rbacv1.ClusterRole
	var binding rbacv1.ClusterRoleBinding
	if err := errors.Join(k8sClient.Get(ctx, key, &role), k8sClient.Get(ctx, key, &binding)); err != nil {
		t.Fatalf("read the grant: %v", err)
	}
	other := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: uniqueName(t, "other")}, Rules: role.Rules}
	mustCreate(ctx, t, other)
	if err := k8sClient.Delete(ctx, &binding); err != nil {
		t.Fatalf("delete the binding: %v", err)
	}
	mustCreate(ctx, t, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: other.Name},
		Subjects:   binding.Subjects,
	})
	declareOperators(ctx, t, p, attributedOperator)

	r.Client = refusingClient(t, refuseGrantWrites)
	if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
		t.Errorf("the pass returned %v while tenant-runtime is bound to a role the operator did not write, want the refusal", err)
	}
	r.Client = refusingClient(t, refuse[*corev1.ResourceQuota]("get"))
	if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
		t.Fatalf("the pass returned %v, want the refused quota", err)
	}
	if err := k8sClient.Get(ctx, key, &binding); !apierrors.IsNotFound(err) {
		t.Errorf("a pass that a step failed left tenant-runtime bound to %s (err=%v)", binding.RoleRef.Name, err)
	}
	r.Client = k8sClient
	if err := errors.Join(pass(ctx, r, p), grantIs(ctx, p, attributedOperator)); err != nil {
		t.Error(err)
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

	t.Run("while the kill-switch holds the Platform", func(t *testing.T) {
		f := awsfake.NewIAM()
		r, p := attributedOn(ctx, t, isolationNamespace, f, attributedOperator)
		suspend(f, p)
		reconcileIAM(ctx, t, r, p)
		if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.Phase; got != "Suspended" {
			t.Fatalf("phase %s, want Suspended", got)
		}
		f.DeleteReturnsErr = errDenied
		revokedWhileHeld(ctx, t, r, p)
	})

	t.Run("while the grant cannot be read", func(t *testing.T) {
		f := awsfake.NewIAM()
		r, p := attributedOn(ctx, t, isolationNamespace, f, attributedOperator)
		f.DeleteReturnsErr = errDenied
		r.Client = refusingClient(t, func(verb string, obj runtime.Object) bool {
			return refuse[*rbacv1.ClusterRole]("get")(verb, obj) || refuse[*rbacv1.ClusterRoleBinding]("get")(verb, obj)
		})
		revokedWhileHeld(ctx, t, r, p)
	})

	t.Run("while no session role is recorded", func(t *testing.T) {
		p := attributedScopingPlatform(ctx, t)
		reconcileOnce(ctx, t, p)
		if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn; got != "" {
			t.Fatalf("status.sessionRoleArn = %q with no IAM client, want empty", got)
		}
		r := newPlatformReconciler()
		r.Client = refusingClient(t, refuse[*corev1.Namespace]("delete"))
		revokedWhileHeld(ctx, t, r, p)
	})

	t.Run("while the vcluster drains", func(t *testing.T) {
		r, p := attributedOn(ctx, t, isolationVCluster, awsfake.NewIAM(), attributedOperator)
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

	// Whatever the Platform's status says, the finalizer waits: one that went would
	// leave the grant for good.
	for name, before := range map[string]func(*testing.T, *controller.PlatformReconciler, *platformv1alpha1.Platform, *awsfake.IAM){
		"namespace tier": func(*testing.T, *controller.PlatformReconciler, *platformv1alpha1.Platform, *awsfake.IAM) {},
		"attribution removed just before": func(t *testing.T, _ *controller.PlatformReconciler, p *platformv1alpha1.Platform, _ *awsfake.IAM) {
			declareOperators(ctx, t, p)
		},
		"no session role recorded": func(t *testing.T, _ *controller.PlatformReconciler, p *platformv1alpha1.Platform, _ *awsfake.IAM) {
			stored := getPlatform(ctx, t, p.Namespace, p.Name)
			stored.Status.SessionRoleArn = ""
			if err := k8sClient.Status().Update(ctx, stored); err != nil {
				t.Fatalf("clear the recorded session role: %v", err)
			}
		},
		"suspended": func(t *testing.T, r *controller.PlatformReconciler, p *platformv1alpha1.Platform, f *awsfake.IAM) {
			suspend(f, p)
			reconcileIAM(ctx, t, r, p)
			if got := getPlatform(ctx, t, p.Namespace, p.Name).Status.Phase; got != "Suspended" {
				t.Fatalf("phase %s, want Suspended", got)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := awsfake.NewIAM()
			r, p := attributedOn(ctx, t, isolationNamespace, f, attributedOperator)
			session := roleNameFromARN(getPlatform(ctx, t, p.Namespace, p.Name).Status.SessionRoleArn)
			before(t, r, p, f)
			deletePlatform(ctx, t, p)

			r.Client = refusingClient(t, refuseGrantWrites)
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
	}

	t.Run("vcluster tier", func(t *testing.T) {
		r, p := attributedOn(ctx, t, isolationVCluster, awsfake.NewIAM(), attributedOperator)
		deletePlatform(ctx, t, p)
		r.Client = refusing
		// While the virtual cluster drains a pass returns no error, and the log is the
		// one place that names the refusal. The vcluster runbook searches for this line.
		if logged := logOf(ctx, r, p); !strings.Contains(logged, "impersonate RBAC cleanup failed") || !strings.Contains(logged, errRefused.Error()) {
			t.Errorf("the log does not say that the revocation was refused: %s", logged)
		}
		app := &unstructured.Unstructured{}
		app.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"})
		app.SetNamespace("argocd")
		app.SetName(p.Name + "-vcluster")
		leaving(t, app)

		// Argo CD uninstalls the release, and what its syncer made on the host goes.
		app.SetFinalizers(nil)
		tenantNS := controller.PlatformNamespace(p)
		synced := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: controller.SyncedHostSAName(tenantNS), Namespace: tenantNS}}
		if err := errors.Join(k8sClient.Update(ctx, app), k8sClient.Delete(ctx, synced)); err != nil {
			t.Fatalf("drain the virtual cluster: %v", err)
		}
		if err := pass(ctx, r, p); !errors.Is(err, errRefused) {
			t.Errorf("the pass after the virtual cluster drained returned %v, want the refusal", err)
		}
		if got := getPlatform(ctx, t, p.Namespace, p.Name); len(got.Finalizers) == 0 {
			t.Error("the finalizer went while the grant is held")
		}
		r.Client = k8sClient
		if err := errors.Join(pass(ctx, r, p), grantIs(ctx, p)); err != nil {
			t.Errorf("after the API server allows the delete: %v", err)
		}
	})
}

// TestPlatformReconciler_TheGrantUnderTheOperatorsRights: the role the operator ships
// with is enough to grant, narrow and revoke. The API server lets no one grant
// or bind what they do not hold themselves, and the rest of these tests run as an
// admin it does not hold to that. Nor does it let the operator update a role that
// somebody gave an aggregationRule. The operator deletes that one and writes its own.
func TestPlatformReconciler_TheGrantUnderTheOperatorsRights(t *testing.T) {
	const bob, carol = "bob@example.com", "carol@example.com"
	ctx := context.Background()
	ensureNs(ctx, t)
	for _, role := range tenantSyncRoles(t) {
		if err := k8sClient.Create(ctx, role.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("install ClusterRole %s: %v", role.Name, err)
		}
	}
	r := newScopingReconciler(awsfake.NewIAM())
	r.Client = actingAs(t, boundServiceAccount(ctx, t, uniqueName(t, "operator"), generatedOperatorRules(t)))
	p := attributedScopingPlatform(ctx, t)
	// The API server's authorizer can trail a role or a binding just written, the
	// operator's own among them, so a refused pass is tried again for a while.
	settle := func(people ...string) {
		t.Helper()
		var err error
		for range 100 {
			// The first pass of a new Platform takes the finalizer.
			if err = errors.Join(pass(ctx, r, p), pass(ctx, r, p)); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := errors.Join(err, grantIs(ctx, p, people...)); err != nil {
			t.Error(err)
		}
	}
	for _, people := range [][]string{{attributedOperator, bob}, {attributedOperator}, {carol}, nil, {attributedOperator}} {
		declareOperators(ctx, t, p, people...)
		settle(people...)
	}

	var role rbacv1.ClusterRole
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: impersonateName(p)}, &role); err != nil {
		t.Fatalf("read the grant: %v", err)
	}
	role.Rules[0].ResourceNames = []string{attributedOperator, bob}
	role.AggregationRule = &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"gather": "me"}}}}
	if err := k8sClient.Update(ctx, &role); err != nil {
		t.Fatalf("have the role gather its rules from others: %v", err)
	}
	own := role.DeepCopy()
	own.AggregationRule = nil
	if err := r.Update(ctx, own); !apierrors.IsForbidden(err) {
		t.Fatalf("the operator updates a role that gathers its rules from others: %v, want the API server to refuse", err)
	}
	settle(attributedOperator)

	deletePlatform(ctx, t, p)
	settle()
}
