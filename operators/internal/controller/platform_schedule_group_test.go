/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

// These tests drive the reconciler against awsfake.Scheduler, which records
// what the reconciler asked AWS for. `ensureArgoWorkflow` panicked on every call
// for its whole life because no test called it, so a function reached only
// through a reconcile path gets a caller here.

func schedulerPlatform(name string, caps ...platformv1alpha1.Capability) *platformv1alpha1.Platform {
	return platformWithCapabilities(name, caps...)
}

// scheduleGroupCfg is the operator configuration the schedule-group tests
// reconcile under: the environment names the group, and the cluster qualifies
// the PlatformId tag.
var scheduleGroupCfg = IAMConfig{Environment: "development", ClusterName: "dev-analytics"}

func TestEnsureScheduleGroup_CreatesTheTenantsGroupWhenAbsent(t *testing.T) {
	f := awsfake.NewScheduler()
	r := &PlatformReconciler{Scheduler: f}

	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	if err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil {
		t.Fatalf("ensureScheduleGroup: %v", err)
	}

	// The name the grant scopes to and the chart derives. If this diverges, every
	// CreateSchedule the tenant issues fails into its own log and nothing else
	// observes it — which is how the nudge path ran without ever firing.
	const want = "development-incident-response"
	if len(f.Creates) != 1 || f.Creates[0] != want {
		t.Fatalf("created groups: got %v, want exactly [%s]", f.Creates, want)
	}
	if got := schedulerScheduleARN("development", p, testScope()); got != "arn:aws:scheduler:us-west-2:123456789012:schedule/"+want+"/*" {
		t.Errorf("the grant does not name the group that was created: %q", got)
	}

	byKey := map[string]string{}
	for _, tg := range f.Tags[want] {
		byKey[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	if byKey["PlatformId"] != "dev-analytics-incident-response" || byKey["Environment"] != "development" || byKey["ManagedBy"] != roleManagedBy {
		t.Errorf("group tags do not attribute it to the tenant: %v", byKey)
	}
	// The BudgetPolicy reconciler groups the CUR by the tenant role's PlatformId,
	// so the group's must be the same value or its invocations land under an id
	// no budget reads.
	roleID := ""
	for _, tg := range tenantRoleTags(p, scheduleGroupCfg) {
		if aws.ToString(tg.Key) == platformIDTagKey {
			roleID = aws.ToString(tg.Value)
		}
	}
	if roleID == "" || roleID != byKey["PlatformId"] {
		t.Errorf("group PlatformId %q, tenant role PlatformId %q: cost attribution splits the tenant", byKey["PlatformId"], roleID)
	}
}

func TestEnsureScheduleGroup_IsIdempotent(t *testing.T) {
	f := awsfake.NewScheduler("development-incident-response")
	r := &PlatformReconciler{Scheduler: f}

	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	for i := 0; i < 3; i++ {
		if err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	if len(f.Creates) != 0 {
		t.Errorf("an existing group must not be recreated, got creates=%v", f.Creates)
	}
}

func TestEnsureScheduleGroup_SkipsPlatformsWithoutTheCapability(t *testing.T) {
	f := awsfake.NewScheduler()
	r := &PlatformReconciler{Scheduler: f}

	// A Platform declaring only SES, and one declaring nothing at all.
	for _, p := range []*platformv1alpha1.Platform{
		schedulerPlatform("ses-only", platformv1alpha1.CapabilitySES),
		schedulerPlatform("bare"),
	} {
		if err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
	}
	if len(f.Gets) != 0 || len(f.Creates) != 0 {
		t.Errorf("a Platform without the capability must make no Scheduler call, got gets=%v creates=%v", f.Gets, f.Creates)
	}
}

func TestEnsureScheduleGroup_NoClientIsNotAnError(t *testing.T) {
	r := &PlatformReconciler{}
	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	if err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil {
		t.Errorf("an unwired client must no-op, matching every other client on the reconciler: %v", err)
	}
}

// A concurrent reconcile of the same Platform can lose the create race. The
// postcondition is that the group exists, so the conflict is success — not an
// error that would fail the whole IAM reconcile and leave the tenant role
// half-written.
func TestEnsureScheduleGroup_ConflictIsSuccess(t *testing.T) {
	f := awsfake.NewScheduler()
	f.CreateErr = &schedulertypes.ConflictException{}
	r := &PlatformReconciler{Scheduler: f}

	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	if err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil {
		t.Errorf("a create conflict means the group exists, which is the postcondition: %v", err)
	}
}

// Any other failure must surface. A group that silently does not exist is the
// dead path this whole change closes, so swallowing the error would reproduce it
// one layer up.
func TestEnsureScheduleGroup_RealFailuresSurface(t *testing.T) {
	t.Run("get", func(t *testing.T) {
		f := awsfake.NewScheduler()
		f.GetErr = errors.New("AccessDeniedException: not authorized to GetScheduleGroup")
		r := &PlatformReconciler{Scheduler: f}
		if err := r.ensureScheduleGroup(context.Background(), schedulerPlatform("ir", platformv1alpha1.CapabilityEventBridgeScheduler), scheduleGroupCfg); err == nil {
			t.Error("a denied GetScheduleGroup must fail the reconcile, not be read as absent")
		}
	})
	t.Run("create", func(t *testing.T) {
		f := awsfake.NewScheduler()
		f.CreateErr = errors.New("AccessDeniedException: not authorized to CreateScheduleGroup")
		r := &PlatformReconciler{Scheduler: f}
		if err := r.ensureScheduleGroup(context.Background(), schedulerPlatform("ir", platformv1alpha1.CapabilityEventBridgeScheduler), scheduleGroupCfg); err == nil {
			t.Error("a denied CreateScheduleGroup must fail the reconcile")
		}
	})
}

// The two paths through ensureIamRole — role already exists, role freshly
// created — each reconcile the schedule group, and each must fail the whole IAM
// reconcile if it cannot. Both branches are asserted because platform_iam.go
// carries a 100% floor as a security-critical file, and because a swallowed
// failure here is the exact defect this change closes: a tenant would be told
// its role reconciled while the group its schedules need did not exist.
func TestEnsureIamRole_ScheduleGroupFailureFailsTheReconcile(t *testing.T) {
	cfg := IAMConfig{
		TenantBaselinePolicyARN: "arn:aws:iam::aws:policy/EksAgentBaseline",
		Environment:             "development",
		ClusterName:             "development-platform",
	}
	p := platformWithCapabilities("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	p.Spec.Tenant = "reliability"

	t.Run("role already exists", func(t *testing.T) {
		fi := awsfake.NewIAM()
		fi.SeedRole(tenantRoleName(cfg.ClusterName, p), "arn:aws:iam::123456789012:role/"+tenantRoleName(cfg.ClusterName, p))
		fs := awsfake.NewScheduler()
		fs.CreateErr = errors.New("AccessDeniedException: not authorized to CreateScheduleGroup")

		r := &PlatformReconciler{IAM: fi, Scheduler: fs}
		got, err := r.ensureIamRole(context.Background(), p, cfg)
		if err == nil {
			t.Fatal("a schedule group that cannot be created must fail the IAM reconcile")
		}
		if got.RoleARN == "" {
			t.Error("the partially-reconciled role ARN must still be reported, matching every sibling failure path")
		}
	})

	t.Run("role freshly created", func(t *testing.T) {
		fs := awsfake.NewScheduler()
		fs.CreateErr = errors.New("AccessDeniedException: not authorized to CreateScheduleGroup")

		r := &PlatformReconciler{IAM: awsfake.NewIAM(), Scheduler: fs}
		got, err := r.ensureIamRole(context.Background(), p, cfg)
		if err == nil {
			t.Fatal("a schedule group that cannot be created must fail the IAM reconcile on the create path too")
		}
		if got.RoleARN == "" {
			t.Error("the newly-created role ARN must still be reported")
		}
	})
}
