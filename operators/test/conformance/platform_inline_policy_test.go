/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

// These tests pin, through Reconcile, how the operator removes the inline
// policies a Platform's declarations leave empty: each pass lists a role's
// inline policies once, and sends DeleteRolePolicy only for a policy the role
// holds.

// invokeRoleFor mirrors the scheduler-invoke role name
// <cluster-name>-<platform>-scheduler-invoke, with scopingEnv as the cluster
// name, as tenantRoleFor does for the tenant role.
func invokeRoleFor(p *platformv1alpha1.Platform) string {
	return scopingEnv + "-" + p.Name + "-scheduler-invoke"
}

// inlinePolicyCalls is what one Reconcile pass sent to the IAM fake's inline
// policy list and delete, in order.
type inlinePolicyCalls struct {
	lists   []iam.ListRolePoliciesInput
	deletes []iam.DeleteRolePolicyInput
}

// listsOf counts the pass's ListRolePolicies calls naming role, one per page.
func (c inlinePolicyCalls) listsOf(role string) int {
	n := 0
	for _, in := range c.lists {
		if aws.ToString(in.RoleName) == role {
			n++
		}
	}
	return n
}

// listedRoles names the role of each of the pass's ListRolePolicies calls,
// for failure messages.
func (c inlinePolicyCalls) listedRoles() []string {
	out := make([]string, 0, len(c.lists))
	for _, in := range c.lists {
		out = append(out, aws.ToString(in.RoleName))
	}
	return out
}

// deleted renders each of the pass's DeleteRolePolicy calls as role/policy,
// for failure messages.
func (c inlinePolicyCalls) deleted() []string {
	out := make([]string, 0, len(c.deletes))
	for _, in := range c.deletes {
		out = append(out, aws.ToString(in.RoleName)+"/"+aws.ToString(in.PolicyName))
	}
	return out
}

// reconcilePass runs Reconcile once and returns the ListRolePolicies and
// DeleteRolePolicy calls that pass sent. The pass must end in the periodic
// requeue, which for these namespace-tier Platforms Reconcile returns only
// after its closing status write, so every reconcile step ran.
func reconcilePass(ctx context.Context, t *testing.T, r *controller.PlatformReconciler, f *awsfake.IAM, p *platformv1alpha1.Platform) inlinePolicyCalls {
	t.Helper()
	f.Lock()
	lists, deletes := len(f.ListInlineCalls), len(f.DeleteInlineCalls)
	f.Unlock()

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.RequeueAfter < 60*time.Second || res.RequeueAfter > 72*time.Second {
		t.Fatalf("reconcile requeued after %v, not the periodic requeue that ends a pass through every step", res.RequeueAfter)
	}

	f.Lock()
	defer f.Unlock()
	return inlinePolicyCalls{
		lists:   append([]iam.ListRolePoliciesInput(nil), f.ListInlineCalls[lists:]...),
		deletes: append([]iam.DeleteRolePolicyInput(nil), f.DeleteInlineCalls[deletes:]...),
	}
}

// updatePlatformSpec applies change to the Platform's current spec through
// the API server.
func updatePlatformSpec(ctx context.Context, t *testing.T, p *platformv1alpha1.Platform, change func(*platformv1alpha1.PlatformSpec)) {
	t.Helper()
	got := getPlatform(ctx, t, p.Namespace, p.Name)
	change(&got.Spec)
	if err := k8sClient.Update(ctx, got); err != nil {
		t.Fatalf("update spec: %v", err)
	}
}

// TestPlatformReconciler_ConvergedReconcileWithNoOptionalInlinePolicyDeclaredSendsNoDeleteRolePolicy:
// a Platform declaring no datastore, capability or direct secret read, on a
// reconciler with no SSM client to resolve a tenant key from, leaves every
// optional inline policy of its tenant role empty. Converging it and
// reconciling it again sends no DeleteRolePolicy, and the converged pass lists
// the tenant role once to learn that it holds none of them.
func TestPlatformReconciler_ConvergedReconcileWithNoOptionalInlinePolicyDeclaredSendsNoDeleteRolePolicy(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	iamFake := awsfake.NewIAM()
	r := newScopingReconciler(iamFake)
	p := scopingPlatform(ctx, t, platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}})

	reconcileIAM(ctx, t, r, p)
	converged := reconcilePass(ctx, t, r, iamFake, p)

	if n := converged.listsOf(tenantRoleFor(p)); n != 1 {
		t.Errorf("the converged pass listed %s's inline policies %d times, want 1: %v", tenantRoleFor(p), n, converged.listedRoles())
	}
	iamFake.Lock()
	sent := inlinePolicyCalls{deletes: append([]iam.DeleteRolePolicyInput(nil), iamFake.DeleteInlineCalls...)}
	iamFake.Unlock()
	if n := len(sent.deletes); n != 0 {
		t.Errorf("the converging passes and the converged one sent %d DeleteRolePolicy calls for a Platform that never declared an optional inline policy: %v",
			n, sent.deleted())
	}
}

// TestPlatformReconciler_EmptiedDeclarationDeletesTheHeldPolicyExactlyOnce:
// an inline policy the operator wrote for a declaration is deleted by exactly
// one DeleteRolePolicy in the pass after the declaration empties, and the pass
// after that sends none.
func TestPlatformReconciler_EmptiedDeclarationDeletesTheHeldPolicyExactlyOnce(t *testing.T) {
	scheduler := []platformv1alpha1.Capability{platformv1alpha1.CapabilityEventBridgeScheduler}
	bucket := platformv1alpha1.DatastoreSpec{Name: "obj", Kind: platformv1alpha1.DatastoreObjectStore}
	queue := platformv1alpha1.DatastoreSpec{Name: "jobs", Kind: platformv1alpha1.DatastoreQueue}

	cases := []struct {
		name    string
		declare func(*platformv1alpha1.PlatformSpec)
		empty   func(*platformv1alpha1.PlatformSpec)
		role    func(*platformv1alpha1.Platform) string
		policy  string
	}{
		{
			name:    "datastore-access on the tenant role",
			declare: func(s *platformv1alpha1.PlatformSpec) { s.Datastores = []platformv1alpha1.DatastoreSpec{bucket} },
			empty:   func(s *platformv1alpha1.PlatformSpec) { s.Datastores = nil },
			role:    tenantRoleFor,
			policy:  "datastore-access",
		},
		{
			name:    "tenant-secrets on the tenant role",
			declare: func(s *platformv1alpha1.PlatformSpec) { s.Identity.DirectSecretReads = []string{"config"} },
			empty:   func(s *platformv1alpha1.PlatformSpec) { s.Identity.DirectSecretReads = nil },
			role:    tenantRoleFor,
			policy:  "tenant-secrets",
		},
		{
			// Dropping the capability also deletes the scheduler-invoke role,
			// which holds no inline policy without a queue datastore.
			name:    "capability-access on the tenant role",
			declare: func(s *platformv1alpha1.PlatformSpec) { s.Identity.Capabilities = scheduler },
			empty:   func(s *platformv1alpha1.PlatformSpec) { s.Identity.Capabilities = nil },
			role:    tenantRoleFor,
			policy:  "capability-access",
		},
		{
			// The bucket keeps datastore-access declared, so the queue's
			// removal empties only the invoke role's send policy.
			name: "sqs-send on the scheduler-invoke role",
			declare: func(s *platformv1alpha1.PlatformSpec) {
				s.Identity.Capabilities = scheduler
				s.Datastores = []platformv1alpha1.DatastoreSpec{bucket, queue}
			},
			empty:  func(s *platformv1alpha1.PlatformSpec) { s.Datastores = []platformv1alpha1.DatastoreSpec{bucket} },
			role:   invokeRoleFor,
			policy: "sqs-send",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ensureNs(ctx, t)

			iamFake := awsfake.NewIAM()
			r := newScopingReconciler(iamFake)
			p := scopingPlatform(ctx, t, platformv1alpha1.IdentitySpec{AllowedModelFamilies: []string{"anthropic"}})
			role := tc.role(p)

			updatePlatformSpec(ctx, t, p, tc.declare)
			reconcileIAM(ctx, t, r, p)
			if _, ok := iamFake.InlinePolicy(role, tc.policy); !ok {
				t.Fatalf("precondition: %s does not hold %s after its declaration converged", role, tc.policy)
			}

			updatePlatformSpec(ctx, t, p, tc.empty)
			emptied := reconcilePass(ctx, t, r, iamFake, p)
			if len(emptied.deletes) != 1 {
				t.Fatalf("the pass after the declaration emptied sent %d DeleteRolePolicy calls, want 1: %v",
					len(emptied.deletes), emptied.deleted())
			}
			if d := emptied.deletes[0]; aws.ToString(d.RoleName) != role || aws.ToString(d.PolicyName) != tc.policy {
				t.Errorf("DeleteRolePolicy named %s/%s, want %s/%s",
					aws.ToString(d.RoleName), aws.ToString(d.PolicyName), role, tc.policy)
			}
			if _, ok := iamFake.InlinePolicy(role, tc.policy); ok {
				t.Errorf("%s still holds %s after the pass that deleted it", role, tc.policy)
			}

			if after := reconcilePass(ctx, t, r, iamFake, p); len(after.deletes) != 0 {
				t.Errorf("the pass after the delete sent %d DeleteRolePolicy calls, want 0: %v", len(after.deletes), after.deleted())
			}
		})
	}
}

// TestPlatformReconciler_ListsEachRolesInlinePoliciesOncePerReconcile: a pass
// lists a role's inline policies once however many of that role's policies
// are empty, and the next pass lists it again. Declaring eventBridgeScheduler
// with no queue datastore leaves datastore-access, tenant-secrets and
// tenant-key-access empty on the tenant role, and sqs-send empty on the
// scheduler-invoke role.
func TestPlatformReconciler_ListsEachRolesInlinePoliciesOncePerReconcile(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	iamFake := awsfake.NewIAM()
	r := newScopingReconciler(iamFake)
	p := scopingPlatform(ctx, t, platformv1alpha1.IdentitySpec{
		AllowedModelFamilies: []string{"anthropic"},
		Capabilities:         []platformv1alpha1.Capability{platformv1alpha1.CapabilityEventBridgeScheduler},
	})

	reconcileIAM(ctx, t, r, p)
	roles := []string{tenantRoleFor(p), invokeRoleFor(p)}
	for pass := 1; pass <= 2; pass++ {
		calls := reconcilePass(ctx, t, r, iamFake, p)
		if len(calls.lists) != len(roles) {
			t.Fatalf("pass %d sent %d ListRolePolicies calls, want one per role (%d): %v", pass, len(calls.lists), len(roles), calls.listedRoles())
		}
		for _, role := range roles {
			if n := calls.listsOf(role); n != 1 {
				t.Errorf("pass %d listed %s's inline policies %d times, want 1", pass, role, n)
			}
		}
	}
}
