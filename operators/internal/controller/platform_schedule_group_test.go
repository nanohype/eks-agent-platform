/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/aws/smithy-go"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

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
	res, err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg)
	if err != nil {
		t.Fatalf("ensureScheduleGroup: %v", err)
	}
	if !res.Managed || res.TagsErr != nil {
		t.Errorf("a group created with its tags is managed and tagged: %+v", res)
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
	f := awsfake.NewScheduler()
	r := &PlatformReconciler{Scheduler: f}

	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	for i := 0; i < 3; i++ {
		if _, err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	if len(f.Creates) != 1 {
		t.Errorf("an existing group must not be recreated, got creates=%v", f.Creates)
	}
	// The tags it was created with are the ones it should carry, so the
	// reconciles after the first read them and write nothing.
	if len(f.ListTags) != 2 || len(f.TagCalls) != 0 {
		t.Errorf("a group carrying its managed tags must be read, not re-tagged: listed %v, tagged %v", f.ListTags, f.TagCalls)
	}
}

// A group whose PlatformId is the bare Platform name bills its schedules under
// an id no budget reads until the tag converges. Only the differing tag is
// sent, and a tag the operator does not manage stays.
func TestEnsureScheduleGroup_ConvergesTagsThatDiffer(t *testing.T) {
	const group = "development-incident-response"
	f := awsfake.NewScheduler(group)
	f.Tags[group] = []schedulertypes.Tag{
		{Key: aws.String("PlatformId"), Value: aws.String("incident-response")},
		{Key: aws.String("Environment"), Value: aws.String("development")},
		{Key: aws.String("ManagedBy"), Value: aws.String(roleManagedBy)},
		{Key: aws.String("Owner"), Value: aws.String("reliability")},
	}
	r := &PlatformReconciler{Scheduler: f}

	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	for i := 0; i < 2; i++ {
		res, err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg)
		if err != nil || res.TagsErr != nil {
			t.Fatalf("reconcile %d: %v, tags: %v", i, err, res.TagsErr)
		}
	}

	if len(f.Creates) != 0 {
		t.Errorf("an existing group must not be recreated, got creates=%v", f.Creates)
	}
	if len(f.ListTags) != 2 || f.ListTags[0] != awsfake.ScheduleGroupARN(group) {
		t.Errorf("each reconcile must read the tags of the group it found, by its ARN: %v", f.ListTags)
	}
	if len(f.TagCalls) != 1 || f.TagCalls[0].Group != group {
		t.Fatalf("the drifted tag must be set on %s once and then left alone, got %v", group, f.TagCalls)
	}
	sent := map[string]string{}
	for _, tg := range f.TagCalls[0].Tags {
		sent[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	if len(sent) != 1 || sent["PlatformId"] != "dev-analytics-incident-response" {
		t.Errorf("only the differing managed tag may be sent, got %v", sent)
	}
	held := map[string]string{}
	for _, tg := range f.Tags[group] {
		held[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	if held["PlatformId"] != "dev-analytics-incident-response" || held["Owner"] != "reliability" || len(held) != 4 {
		t.Errorf("the group must carry the tenant role's PlatformId and keep its other tags, got %v", held)
	}
}

// A group missing a managed tag altogether gets it.
func TestEnsureScheduleGroup_AddsAMissingManagedTag(t *testing.T) {
	const group = "development-incident-response"
	f := awsfake.NewScheduler(group)
	f.Tags[group] = []schedulertypes.Tag{
		{Key: aws.String("PlatformId"), Value: aws.String("dev-analytics-incident-response")},
		{Key: aws.String("Environment"), Value: aws.String("development")},
	}
	r := &PlatformReconciler{Scheduler: f}

	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	if res, err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil || res.TagsErr != nil {
		t.Fatalf("ensureScheduleGroup: %v, tags: %v", err, res.TagsErr)
	}
	if len(f.TagCalls) != 1 || len(f.TagCalls[0].Tags) != 1 ||
		aws.ToString(f.TagCalls[0].Tags[0].Key) != "ManagedBy" || aws.ToString(f.TagCalls[0].Tags[0].Value) != roleManagedBy {
		t.Errorf("the missing ManagedBy tag must be set, and only it: %v", f.TagCalls)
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
		res, err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg)
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		if res.Managed {
			t.Errorf("%s: a Platform without the capability has no group to report on", p.Name)
		}
	}
	if len(f.Gets) != 0 || len(f.Creates) != 0 || len(f.ListTags) != 0 || len(f.TagCalls) != 0 {
		t.Errorf("a Platform without the capability must make no Scheduler call, got gets=%v creates=%v listed=%v tagged=%v",
			f.Gets, f.Creates, f.ListTags, f.TagCalls)
	}
}

func TestEnsureScheduleGroup_NoClientIsNotAnError(t *testing.T) {
	r := &PlatformReconciler{}
	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	if res, err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg); err != nil || res.Managed {
		t.Errorf("an unwired client must no-op, matching every other client on the reconciler: %v, %+v", err, res)
	}
}

// racedScheduler is a Scheduler whose group someone else creates, with tags of
// their own, between the reconciler's GetScheduleGroup and its
// CreateScheduleGroup, so the create conflicts.
type racedScheduler struct {
	*awsfake.Scheduler
	tags []schedulertypes.Tag
}

func (s racedScheduler) CreateScheduleGroup(ctx context.Context, in *scheduler.CreateScheduleGroupInput, opts ...func(*scheduler.Options)) (*scheduler.CreateScheduleGroupOutput, error) {
	s.Lock()
	s.Existing[aws.ToString(in.Name)] = true
	s.Tags[aws.ToString(in.Name)] = s.tags
	s.Unlock()
	return s.Scheduler.CreateScheduleGroup(ctx, in, opts...)
}

// The group can be created between the step's read and its create, by another
// replica's reconcile of the same Platform or out of band. The postcondition is
// that the group exists, so the conflict is success, not an error that would
// fail the whole IAM reconcile and leave the tenant role half-written. The
// group carries whatever tags its creator gave it, so the step reads it again
// and converges them, as for any group that exists.
func TestEnsureScheduleGroup_ConflictConvergesTheCreatorsTags(t *testing.T) {
	f := awsfake.NewScheduler()
	r := &PlatformReconciler{Scheduler: racedScheduler{Scheduler: f, tags: []schedulertypes.Tag{
		{Key: aws.String(platformIDTagKey), Value: aws.String("incident-response")},
	}}}

	p := schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	res, err := r.ensureScheduleGroup(context.Background(), p, scheduleGroupCfg)
	if err != nil || !res.Managed || res.TagsErr != nil {
		t.Fatalf("a create conflict means the group exists, which is the postcondition: %v, %+v", err, res)
	}
	if len(f.Gets) != 2 || len(f.ListTags) != 1 {
		t.Errorf("the group must be read again after the conflict and its tags listed: gets %v, tag reads %v", f.Gets, f.ListTags)
	}
	held := map[string]string{}
	for _, tg := range f.Tags["development-incident-response"] {
		held[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	if want := platformCostID(scheduleGroupCfg.ClusterName, p.Name); held[platformIDTagKey] != want {
		t.Errorf("the creator's PlatformId must be converged to %q: %v", want, held)
	}
}

// A conflict whose group no read then finds fails the step, as a failed first
// read does, and the next pass reads it again.
func TestEnsureScheduleGroup_ConflictWithNoGroupToReadFails(t *testing.T) {
	f := awsfake.NewScheduler()
	f.CreateErr = &schedulertypes.ConflictException{Message: aws.String("Schedule group development-incident-response already exists.")}
	r := &PlatformReconciler{Scheduler: f}

	_, err := r.ensureScheduleGroup(context.Background(), schedulerPlatform("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler), scheduleGroupCfg)
	var notFound *schedulertypes.ResourceNotFoundException
	if !errors.As(err, &notFound) || !strings.Contains(err.Error(), "after its create conflicted") {
		t.Errorf("a group the conflict says exists but no read finds must fail the step, naming the conflict: %v", err)
	}
}

// Any other failure must surface. A group that silently does not exist is the
// dead path this whole change closes, so swallowing the error would reproduce it
// one layer up.
func TestEnsureScheduleGroup_RealFailuresSurface(t *testing.T) {
	t.Run("get", func(t *testing.T) {
		f := awsfake.NewScheduler()
		f.GetErr = schedulerDenied("GetScheduleGroup")
		r := &PlatformReconciler{Scheduler: f}
		if _, err := r.ensureScheduleGroup(context.Background(), schedulerPlatform("ir", platformv1alpha1.CapabilityEventBridgeScheduler), scheduleGroupCfg); err == nil {
			t.Error("a denied GetScheduleGroup must fail the reconcile, not be read as absent")
		}
	})
	t.Run("create", func(t *testing.T) {
		f := awsfake.NewScheduler()
		f.CreateErr = schedulerDenied("CreateScheduleGroup")
		r := &PlatformReconciler{Scheduler: f}
		if _, err := r.ensureScheduleGroup(context.Background(), schedulerPlatform("ir", platformv1alpha1.CapabilityEventBridgeScheduler), scheduleGroupCfg); err == nil {
			t.Error("a denied CreateScheduleGroup must fail the reconcile")
		}
	})
}

// schedulerDenied is EventBridge Scheduler refusing a call for want of a grant,
// as the SDK hands it back.
func schedulerDenied(action string) error {
	return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: scheduler:" + action}
}

// A tag read or write that is refused does not fail the step: the group exists
// and serves the tenant's schedules whatever its tags say. The refusal comes
// back in the result, typed and naming the group, for the Platform to report.
func TestEnsureScheduleGroup_TagRefusalsAreReportedNotFatal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deny   func(*awsfake.Scheduler)
		action string
	}{
		{"list tags", func(f *awsfake.Scheduler) { f.ListTagsErr = schedulerDenied("ListTagsForResource") }, "list tags on schedule group development-ir"},
		{"tag", func(f *awsfake.Scheduler) { f.TagErr = schedulerDenied("TagResource") }, "tag schedule group development-ir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.NewScheduler("development-ir")
			tc.deny(f)
			r := &PlatformReconciler{Scheduler: f}
			res, err := r.ensureScheduleGroup(context.Background(), schedulerPlatform("ir", platformv1alpha1.CapabilityEventBridgeScheduler), scheduleGroupCfg)
			if err != nil {
				t.Fatalf("a refused tag call must not fail the step: %v", err)
			}
			if !res.Managed {
				t.Error("the group exists, so the step manages it")
			}
			var apiErr smithy.APIError
			if !errors.As(res.TagsErr, &apiErr) || apiErr.ErrorCode() != "AccessDeniedException" {
				t.Fatalf("the refusal must come back typed, as AccessDeniedException: %v", res.TagsErr)
			}
			if !strings.Contains(res.TagsErr.Error(), tc.action) {
				t.Errorf("the refusal must name the call and the group: %v", res.TagsErr)
			}
		})
	}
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

// The group step reads the group's tags before the tenant's secrets policy,
// key policy and Pod Identity steps run. On both paths through ensureIamRole a
// refused tag read must leave those steps to run: a tenant whose cost tags
// cannot be read is still bound to its role.
func TestEnsureIamRole_ScheduleGroupTagRefusalLetsLaterStepsRun(t *testing.T) {
	cfg := IAMConfig{
		TenantBaselinePolicyARN: "arn:aws:iam::aws:policy/EksAgentBaseline",
		Environment:             "development",
		ClusterName:             "development-platform",
	}
	p := platformWithCapabilities("incident-response", platformv1alpha1.CapabilityEventBridgeScheduler)
	p.Spec.Tenant = "reliability"
	role := tenantRoleName(cfg.ClusterName, p)

	for _, tc := range []struct {
		name string
		seed func(*awsfake.IAM)
	}{
		{"role already exists", func(fi *awsfake.IAM) { fi.SeedRole(role, "arn:aws:iam::123456789012:role/"+role) }},
		{"role freshly created", func(*awsfake.IAM) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fi, fe := awsfake.NewIAM(), awsfake.NewEKS()
			tc.seed(fi)
			fs := awsfake.NewScheduler("development-incident-response")
			fs.ListTagsErr = schedulerDenied("ListTagsForResource")

			r := &PlatformReconciler{IAM: fi, EKS: fe, Scheduler: fs}
			got, err := r.ensureIamRole(context.Background(), p, cfg)
			if err != nil {
				t.Fatalf("a refused tag read must not fail the IAM step: %v", err)
			}
			var apiErr smithy.APIError
			if !got.ScheduleGroup.Managed || !errors.As(got.ScheduleGroup.TagsErr, &apiErr) || apiErr.ErrorCode() != "AccessDeniedException" {
				t.Errorf("the refusal must reach the caller on the result: %+v", got.ScheduleGroup)
			}
			if got.PodIdentity == nil || len(fe.CreateCalls) == 0 {
				t.Errorf("the tenant's Pod Identity must still be bound after the refusal: binding %+v, associations created %d",
					got.PodIdentity, len(fe.CreateCalls))
			}
		})
	}
}

// The Platform reports what the group step did with its tags: converged, or
// not, with the refusal, a warning event and a count. A pass that managed no
// group removes the condition an earlier pass wrote.
func TestReportScheduleGroup(t *testing.T) {
	tagged := func(p *platformv1alpha1.Platform) *metav1.Condition {
		return apimeta.FindStatusCondition(p.Status.Conditions, conditionScheduleGroupTagged)
	}
	unconverged := func(p *platformv1alpha1.Platform) float64 {
		return testutil.ToFloat64(scheduleGroupTagsUnconvergedTotal.WithLabelValues(p.Namespace, p.Name))
	}

	t.Run("not managed", func(t *testing.T) {
		rec := events.NewFakeRecorder(4)
		p := schedulerPlatform("bare")
		p.Status.Conditions = []metav1.Condition{scheduleGroupTaggedCondition(p, nil)}
		(&PlatformReconciler{Recorder: rec}).reportScheduleGroup(context.Background(), p, scheduleGroupResult{})
		if c := tagged(p); c != nil {
			t.Errorf("a pass that managed no group must remove the condition an earlier pass wrote: %+v", c)
		}
		if len(rec.Events) != 0 {
			t.Errorf("no group, no event: %d recorded", len(rec.Events))
		}
	})

	t.Run("converged", func(t *testing.T) {
		rec := events.NewFakeRecorder(4)
		p := schedulerPlatform("ir", platformv1alpha1.CapabilityEventBridgeScheduler)
		p.Generation = 3
		before := unconverged(p)
		(&PlatformReconciler{Recorder: rec}).reportScheduleGroup(context.Background(), p, scheduleGroupResult{Managed: true})
		if c := tagged(p); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Converged" || c.ObservedGeneration != 3 {
			t.Errorf("tags in place read True, Converged, at the Platform's generation: %+v", c)
		}
		if len(rec.Events) != 0 {
			t.Errorf("converged tags raise no warning: %d recorded", len(rec.Events))
		}
		if after := unconverged(p); after != before {
			t.Errorf("converged tags count nothing: %v -> %v", before, after)
		}
	})

	t.Run("refused", func(t *testing.T) {
		rec := events.NewFakeRecorder(4)
		p := schedulerPlatform("ir-refused", platformv1alpha1.CapabilityEventBridgeScheduler)
		p.Generation = 3
		before := unconverged(p)
		refusal := schedulerDenied("ListTagsForResource")
		(&PlatformReconciler{Recorder: rec}).reportScheduleGroup(context.Background(), p, scheduleGroupResult{Managed: true, TagsErr: refusal})
		c := tagged(p)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "NotConverged" || c.ObservedGeneration != 3 ||
			!strings.Contains(c.Message, "AccessDeniedException") {
			t.Errorf("a refusal reads False, NotConverged, at the Platform's generation, and carries the refusal: %+v", c)
		}
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "Warning") || !strings.Contains(ev, "ScheduleGroupTagsNotConverged") || !strings.Contains(ev, "AccessDeniedException") {
				t.Errorf("the event must be a warning naming the reason and the refusal: %q", ev)
			}
		default:
			t.Error("a refusal must raise a warning event")
		}
		if after := unconverged(p); after != before+1 {
			t.Errorf("a refusal counts once on agents_schedule_group_tags_unconverged_total: %v -> %v", before, after)
		}
	})

	// A status write that changes the message re-enqueues the Platform at
	// once, so a refusal whose every call carries a new request ID would
	// reconcile the Platform as fast as AWS answers.
	t.Run("a persisting refusal writes one message", func(t *testing.T) {
		rec := events.NewFakeRecorder(4)
		p := schedulerPlatform("ir-persisting", platformv1alpha1.CapabilityEventBridgeScheduler)
		r := &PlatformReconciler{Recorder: rec}
		r.reportScheduleGroup(context.Background(), p, scheduleGroupResult{Managed: true, TagsErr: sdkTagsRefusal("9a3c-first")})
		first := tagged(p).Message
		r.reportScheduleGroup(context.Background(), p, scheduleGroupResult{Managed: true, TagsErr: sdkTagsRefusal("51d7-second")})
		if second := tagged(p).Message; second != first || strings.Contains(first, "9a3c-first") {
			t.Errorf("a refusal that persists must write one message, without its request ID:\n%q\n%q", first, second)
		}
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "9a3c-first") {
				t.Errorf("the warning event carries the full error, request ID included: %q", ev)
			}
		default:
			t.Error("a refusal must raise a warning event")
		}
	})
}
