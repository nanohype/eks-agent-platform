/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

// condScheduleGroupTagged is the Platform status condition the reconciler
// writes for the managed tags on the Platform's schedule group.
const condScheduleGroupTagged = "ScheduleGroupTagged"

// unconvergedTags reads the Platform's agents_schedule_group_tags_unconverged_total
// series from the operator's metrics registry, and whether it holds one.
func unconvergedTags(t *testing.T, p *platformv1alpha1.Platform) (float64, bool) {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather the operator's metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != "agents_schedule_group_tags_unconverged_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["namespace"] == p.Namespace && labels["platform"] == p.Name {
				return m.GetCounter().GetValue(), true
			}
		}
	}
	return 0, false
}

// TestPlatformReconciler_ScheduleGroupTagRefusalIsReportedOnTheCondition: a
// Platform whose existing schedule group refuses the tag read still converges,
// through its closing status write and periodic requeue, and reports the
// refusal on ScheduleGroupTagged and agents_schedule_group_tags_unconverged_total.
// Once the read is allowed, the next pass sets the group's tags, the condition
// reads True, and the count stops. Deleting the Platform drops its series.
func TestPlatformReconciler_ScheduleGroupTagRefusalIsReportedOnTheCondition(t *testing.T) {
	ctx := context.Background()
	ensureNs(ctx, t)

	r := newScopingReconciler(awsfake.NewIAM())
	p := scopingPlatform(ctx, t, platformv1alpha1.IdentitySpec{
		AllowedModelFamilies: []string{"anthropic"},
		Capabilities:         []platformv1alpha1.Capability{platformv1alpha1.CapabilityEventBridgeScheduler},
	})
	group := scopingEnv + "-" + p.Name
	sched := awsfake.NewScheduler(group)
	sched.ListTagsErr = &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: scheduler:ListTagsForResource"}
	r.Scheduler = sched

	reconcileIAM(ctx, t, r, p)
	got := getPlatform(ctx, t, p.Namespace, p.Name)
	if got.Status.Phase != phaseReady {
		t.Errorf("status.phase: got %q want %q; a refused tag read must not hold the Platform back", got.Status.Phase, phaseReady)
	}
	c := apimeta.FindStatusCondition(got.Status.Conditions, condScheduleGroupTagged)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "NotConverged" || !strings.Contains(c.Message, "AccessDeniedException") {
		t.Fatalf("a refused tag read must read False, NotConverged, carrying the refusal: %+v", c)
	}
	refused, ok := unconvergedTags(t, p)
	if !ok || refused < 1 {
		t.Errorf("a refused tag read must count on agents_schedule_group_tags_unconverged_total: %v (series held: %v)", refused, ok)
	}

	sched.Lock()
	sched.ListTagsErr = nil
	sched.Unlock()
	reconcileIAM(ctx, t, r, p)
	got = getPlatform(ctx, t, p.Namespace, p.Name)
	if c := apimeta.FindStatusCondition(got.Status.Conditions, condScheduleGroupTagged); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Converged" {
		t.Errorf("once the read is allowed the tags converge and the condition reads True: %+v", c)
	}
	if after, _ := unconvergedTags(t, p); after != refused {
		t.Errorf("converged tags must count nothing more: %v -> %v", refused, after)
	}
	sched.Lock()
	held := map[string]string{}
	for _, tg := range sched.Tags[group] {
		held[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	sched.Unlock()
	if held["PlatformId"] == "" || held["Environment"] != scopingEnv || held["ManagedBy"] == "" {
		t.Errorf("the group must carry its managed tags once the read is allowed: %v", held)
	}

	if err := k8sClient.Delete(ctx, got); err != nil {
		t.Fatalf("delete platform: %v", err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}); err != nil {
		t.Fatalf("finalizer reconcile: %v", err)
	}
	if v, ok := unconvergedTags(t, p); ok {
		t.Errorf("a deleted Platform must leave no agents_schedule_group_tags_unconverged_total series: %v", v)
	}
}
