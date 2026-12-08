/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// scheduleGroupName is the EventBridge Scheduler group a Platform declaring the
// eventBridgeScheduler capability owns. Composed the same way every other
// tenant-scoped AWS name in this system is — <env>-<platform> — so the operator's
// grant, the invoke role's trust condition and the tenant chart all derive it
// rather than being handed it. Nothing publishes it, because there is nothing to
// publish that the composer does not already know.
func scheduleGroupName(env string, p *platformv1alpha1.Platform) string {
	return fmt.Sprintf("%s-%s", env, p.Name)
}

// ensureScheduleGroup makes the tenant's schedule group exist.
//
// Without it every CreateSchedule the tenant issues fails — with
// ResourceNotFoundException if the group is missing, and with AccessDenied if it
// exists but the grant names a different one. Both surface only in the caller's
// own error handling, which is how the incident-response nudge path ran for its
// whole life without firing a single schedule: the app logged a warning and
// carried on, and no gate anywhere reads a runtime log.
//
// Create-if-absent, never delete. Deleting a schedule group deletes every
// schedule inside it, and those are the tenant's, written at runtime. The
// operator holds no delete here for the same reason it holds none on a
// datastore: the isolation boundary is enforced by permission, not by finalizer
// logic. A group outlives its Platform, which costs nothing — an empty schedule
// group is not billed.
//
// The group's PlatformId tag is the tenant role's: the cluster-qualified
// platformCostID, which is what the BudgetPolicy reconciler queries the CUR
// for. A schedule's invocations are billed against the group's tags, so a bare
// Platform name here would put them under an id no budget reads. A group that
// already exists has its managed tags converged to these values.
//
// A tag read or write that fails is returned in the result rather than as the
// error. The group serves the tenant's schedules whatever its tags say, and
// only the cost id its schedules' invocations bill under depends on them, so a
// failure there is reported on the Platform's ScheduleGroupTagged condition
// and retried by the next reconcile, rather than holding back the tenant's
// secrets policy, key policy and Pod Identity steps that follow this one.
func (r *PlatformReconciler) ensureScheduleGroup(ctx context.Context, p *platformv1alpha1.Platform, cfg IAMConfig) (scheduleGroupResult, error) {
	if !hasCapability(p, platformv1alpha1.CapabilityEventBridgeScheduler) {
		return scheduleGroupResult{}, nil
	}
	if r.Scheduler == nil {
		return scheduleGroupResult{}, nil
	}

	name := scheduleGroupName(cfg.Environment, p)
	tags := scheduleGroupTags(cfg, p)

	group, err := r.Scheduler.GetScheduleGroup(ctx, &scheduler.GetScheduleGroupInput{Name: aws.String(name)})
	if err == nil {
		return scheduleGroupResult{
			Managed: true,
			TagsErr: r.convergeScheduleGroupTags(ctx, name, aws.ToString(group.Arn), tags),
		}, nil
	}
	var notFound *schedulertypes.ResourceNotFoundException
	if !errors.As(err, &notFound) {
		return scheduleGroupResult{}, fmt.Errorf("get schedule group %s: %w", name, err)
	}

	_, err = r.Scheduler.CreateScheduleGroup(ctx, &scheduler.CreateScheduleGroupInput{
		Name: aws.String(name),
		Tags: tags,
	})
	if err != nil {
		// A concurrent reconcile of the same Platform can win the race. The
		// group existing is the whole postcondition, so that is success.
		var conflict *schedulertypes.ConflictException
		if errors.As(err, &conflict) {
			return scheduleGroupResult{Managed: true}, nil
		}
		return scheduleGroupResult{}, fmt.Errorf("create schedule group %s: %w", name, err)
	}
	return scheduleGroupResult{Managed: true}, nil
}

// scheduleGroupResult is what ensureScheduleGroup reconciled.
type scheduleGroupResult struct {
	// Managed is true when the Platform declares eventBridgeScheduler and this
	// pass made its schedule group exist.
	Managed bool
	// TagsErr is why the group's managed tags were not read or set this pass,
	// nil when they were.
	TagsErr error
}

// reportScheduleGroup puts the schedule-group step's tag outcome on the
// Platform: the ScheduleGroupTagged condition, and a warning event while the
// tags are not converged. A Platform whose group this pass did not manage keeps
// whatever condition it had.
func (r *PlatformReconciler) reportScheduleGroup(ctx context.Context, p *platformv1alpha1.Platform, group scheduleGroupResult) {
	if !group.Managed {
		return
	}
	upsertCondition(&p.Status.Conditions, scheduleGroupTaggedCondition(p, group.TagsErr))
	if group.TagsErr == nil {
		return
	}
	log.FromContext(ctx).Error(group.TagsErr, "schedule group tags not converged; reported on "+conditionScheduleGroupTagged)
	r.recordWarning(p, "ScheduleGroupTagsNotConverged", "ReconcileScheduleGroup",
		"schedule group tags not read or set, so its schedules' invocations bill under whatever PlatformId it carries: %s",
		group.TagsErr.Error())
}

// conditionScheduleGroupTagged reports whether a Platform's schedule group
// carries the tags the operator manages on it.
const conditionScheduleGroupTagged = "ScheduleGroupTagged"

// scheduleGroupTaggedCondition is the ScheduleGroupTagged condition for a pass
// whose tag convergence ended with tagsErr. False does not fail the Platform:
// its schedules run whatever the group's tags say, and the condition says
// which cost id their invocations may bill under instead.
func scheduleGroupTaggedCondition(p *platformv1alpha1.Platform, tagsErr error) metav1.Condition {
	cond := metav1.Condition{
		Type:               conditionScheduleGroupTagged,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: p.Generation,
	}
	if tagsErr == nil {
		cond.Status = metav1.ConditionTrue
		cond.Reason = "Converged"
		cond.Message = "the schedule group carries the PlatformId, Environment and ManagedBy tags the operator manages"
		return cond
	}
	cond.Status = metav1.ConditionFalse
	cond.Reason = "NotConverged"
	cond.Message = "the schedule group's managed tags were not read or set, so its schedules' invocations " +
		"bill under whatever PlatformId it carries until a reconcile sets them: " + tagsErr.Error()
	return cond
}

// scheduleGroupTags are the tags the operator manages on a tenant's schedule
// group.
func scheduleGroupTags(cfg IAMConfig, p *platformv1alpha1.Platform) []schedulertypes.Tag {
	return []schedulertypes.Tag{
		{Key: aws.String(platformIDTagKey), Value: aws.String(platformCostID(cfg.ClusterName, p.Name))},
		{Key: aws.String("Environment"), Value: aws.String(cfg.Environment)},
		{Key: aws.String("ManagedBy"), Value: aws.String(roleManagedBy)},
	}
}

// convergeScheduleGroupTags sets every managed tag an existing group lacks or
// carries with another value. Tags given at creation are never written again
// otherwise, so a group whose PlatformId differs from the tenant role's would
// go on billing its schedules under an id no budget reads. Only the differing
// tags are sent, and none is removed: a tag the operator does not manage is
// left as it is.
func (r *PlatformReconciler) convergeScheduleGroupTags(ctx context.Context, name, arn string, want []schedulertypes.Tag) error {
	out, err := r.Scheduler.ListTagsForResource(ctx, &scheduler.ListTagsForResourceInput{ResourceArn: aws.String(arn)})
	if err != nil {
		return fmt.Errorf("list tags on schedule group %s: %w", name, err)
	}
	have := make(map[string]string, len(out.Tags))
	for _, t := range out.Tags {
		have[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	var drift []schedulertypes.Tag
	for _, t := range want {
		if v, ok := have[aws.ToString(t.Key)]; !ok || v != aws.ToString(t.Value) {
			drift = append(drift, t)
		}
	}
	if len(drift) == 0 {
		return nil
	}
	if _, err := r.Scheduler.TagResource(ctx, &scheduler.TagResourceInput{ResourceArn: aws.String(arn), Tags: drift}); err != nil {
		return fmt.Errorf("tag schedule group %s: %w", name, err)
	}
	keys := make([]string, 0, len(drift))
	for _, t := range drift {
		keys = append(keys, aws.ToString(t.Key))
	}
	// A retagged PlatformId moves the group's schedule invocations to another
	// cost id, so the write is logged with the keys it set.
	log.FromContext(ctx).Info("set schedule group tags", "group", name, "keys", keys)
	return nil
}
