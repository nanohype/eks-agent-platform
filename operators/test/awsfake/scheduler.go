/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package awsfake

import (
	"context"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"

	"github.com/nanohype/eks-agent-platform/operators/internal/awsclients"
)

var _ awsclients.Scheduler = (*Scheduler)(nil)

// DefaultRegion is the region the Scheduler fake mints schedule group ARNs in.
const DefaultRegion = "us-west-2"

// scheduleGroupARNPrefix is what every schedule group ARN the fake mints
// starts with; the group's name follows it.
const scheduleGroupARNPrefix = "arn:aws:scheduler:" + DefaultRegion + ":" + DefaultAccountID + ":schedule-group/"

// ScheduleGroupARN is the ARN the fake gives the named schedule group.
func ScheduleGroupARN(name string) string {
	return scheduleGroupARNPrefix + name
}

// TagCall is one TagResource call: the group its ARN named, or the whole ARN
// when it names no schedule group, and the tags it carried.
type TagCall struct {
	Group string
	Tags  []schedulertypes.Tag
}

// Scheduler is an in-memory awsclients.Scheduler holding schedule groups by
// name, with their tags, and recording what it was asked for. GetScheduleGroup
// on a group it does not hold gets ResourceNotFoundException, and
// CreateScheduleGroup of one it already holds gets ConflictException, as
// EventBridge Scheduler answers. ListTagsForResource and TagResource name the
// group by ARN, as Scheduler's do: an ARN that names no schedule group gets
// ValidationException, and one naming a group the fake does not hold gets
// ResourceNotFoundException.
type Scheduler struct {
	sync.Mutex

	// Existing holds the schedule groups that exist.
	Existing map[string]bool
	// Tags holds each group's tags: those it was created with, as TagResource
	// has changed them since. A group seeded by NewScheduler has none.
	Tags map[string][]schedulertypes.Tag
	// GetErr, CreateErr, ListTagsErr and TagErr fail GetScheduleGroup,
	// CreateScheduleGroup, ListTagsForResource and TagResource.
	GetErr      error
	CreateErr   error
	ListTagsErr error
	TagErr      error

	// Gets records the group every GetScheduleGroup call named, ahead of
	// GetErr.
	Gets []string
	// Creates records the group every CreateScheduleGroup call named, ahead of
	// CreateErr.
	Creates []string
	// ListTags records the ARN every ListTagsForResource call named, ahead of
	// ListTagsErr.
	ListTags []string
	// TagCalls records every TagResource call, ahead of TagErr.
	TagCalls []TagCall
}

// NewScheduler returns a Scheduler holding the existing groups, with no tags.
func NewScheduler(existing ...string) *Scheduler {
	f := &Scheduler{Existing: map[string]bool{}, Tags: map[string][]schedulertypes.Tag{}}
	for _, e := range existing {
		f.Existing[e] = true
	}
	return f
}

// GetScheduleGroup returns a group that exists.
func (f *Scheduler) GetScheduleGroup(_ context.Context, in *scheduler.GetScheduleGroupInput, _ ...func(*scheduler.Options)) (*scheduler.GetScheduleGroupOutput, error) {
	f.Lock()
	defer f.Unlock()
	name := aws.ToString(in.Name)
	f.Gets = append(f.Gets, name)
	if f.GetErr != nil {
		return nil, f.GetErr
	}
	if f.Existing[name] {
		return &scheduler.GetScheduleGroupOutput{
			Arn:   aws.String(ScheduleGroupARN(name)),
			Name:  in.Name,
			State: schedulertypes.ScheduleGroupStateActive,
		}, nil
	}
	return nil, &schedulertypes.ResourceNotFoundException{Message: aws.String("Schedule group " + name + " does not exist.")}
}

// CreateScheduleGroup creates a group that does not exist, with the tags the
// call carries.
func (f *Scheduler) CreateScheduleGroup(_ context.Context, in *scheduler.CreateScheduleGroupInput, _ ...func(*scheduler.Options)) (*scheduler.CreateScheduleGroupOutput, error) {
	f.Lock()
	defer f.Unlock()
	name := aws.ToString(in.Name)
	f.Creates = append(f.Creates, name)
	if f.CreateErr != nil {
		return nil, f.CreateErr
	}
	if f.Existing[name] {
		return nil, &schedulertypes.ConflictException{Message: aws.String("Schedule group " + name + " already exists.")}
	}
	if f.Existing == nil {
		f.Existing = map[string]bool{}
	}
	if f.Tags == nil {
		f.Tags = map[string][]schedulertypes.Tag{}
	}
	f.Existing[name] = true
	f.Tags[name] = append([]schedulertypes.Tag(nil), in.Tags...)
	return &scheduler.CreateScheduleGroupOutput{ScheduleGroupArn: aws.String(ScheduleGroupARN(name))}, nil
}

// ListTagsForResource returns the tags of the group the ARN names.
func (f *Scheduler) ListTagsForResource(_ context.Context, in *scheduler.ListTagsForResourceInput, _ ...func(*scheduler.Options)) (*scheduler.ListTagsForResourceOutput, error) {
	f.Lock()
	defer f.Unlock()
	arn := aws.ToString(in.ResourceArn)
	f.ListTags = append(f.ListTags, arn)
	if f.ListTagsErr != nil {
		return nil, f.ListTagsErr
	}
	name, err := f.heldGroup(arn)
	if err != nil {
		return nil, err
	}
	return &scheduler.ListTagsForResourceOutput{Tags: append([]schedulertypes.Tag(nil), f.Tags[name]...)}, nil
}

// TagResource sets the call's tags on the group the ARN names: a key the group
// already carries takes the new value, and every other tag stays.
func (f *Scheduler) TagResource(_ context.Context, in *scheduler.TagResourceInput, _ ...func(*scheduler.Options)) (*scheduler.TagResourceOutput, error) {
	f.Lock()
	defer f.Unlock()
	arn := aws.ToString(in.ResourceArn)
	group := strings.TrimPrefix(arn, scheduleGroupARNPrefix)
	f.TagCalls = append(f.TagCalls, TagCall{Group: group, Tags: append([]schedulertypes.Tag(nil), in.Tags...)})
	if f.TagErr != nil {
		return nil, f.TagErr
	}
	name, err := f.heldGroup(arn)
	if err != nil {
		return nil, err
	}
	if f.Tags == nil {
		f.Tags = map[string][]schedulertypes.Tag{}
	}
	held := f.Tags[name]
	for _, t := range in.Tags {
		replaced := false
		for i := range held {
			if aws.ToString(held[i].Key) == aws.ToString(t.Key) {
				held[i].Value = t.Value
				replaced = true
				break
			}
		}
		if !replaced {
			held = append(held, t)
		}
	}
	f.Tags[name] = held
	return &scheduler.TagResourceOutput{}, nil
}

// heldGroup is the name of the group an ARN names, or the error Scheduler
// answers when the ARN names no schedule group or one that does not exist.
// The caller holds the lock.
func (f *Scheduler) heldGroup(arn string) (string, error) {
	name, ok := strings.CutPrefix(arn, scheduleGroupARNPrefix)
	if !ok || name == "" {
		return "", &schedulertypes.ValidationException{Message: aws.String("Invalid schedule group ARN " + arn)}
	}
	if !f.Existing[name] {
		return "", &schedulertypes.ResourceNotFoundException{Message: aws.String("Schedule group " + name + " does not exist.")}
	}
	return name, nil
}
