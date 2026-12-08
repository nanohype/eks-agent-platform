/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package awsfake_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"

	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
)

// TestSchedulerRefusesWhatSchedulerRefuses: reading a group that does not
// exist is ResourceNotFound, and creating one that does is a conflict.
func TestSchedulerRefusesWhatSchedulerRefuses(t *testing.T) {
	ctx := context.Background()
	get := func(f *awsfake.Scheduler, name string) error {
		_, err := f.GetScheduleGroup(ctx, &scheduler.GetScheduleGroupInput{Name: aws.String(name)})
		return err
	}
	create := func(f *awsfake.Scheduler, name string) error {
		_, err := f.CreateScheduleGroup(ctx, &scheduler.CreateScheduleGroupInput{Name: aws.String(name)})
		return err
	}
	cases := []struct {
		name string
		call func(*awsfake.Scheduler) error
		want func(error) bool
	}{
		{name: "reading an absent group", call: func(f *awsfake.Scheduler) error { return get(f, "dev-b") },
			want: func(err error) bool { return is[*schedulertypes.ResourceNotFoundException](err) }},
		{name: "reading a held group", call: func(f *awsfake.Scheduler) error { return get(f, "dev-a") }},
		{name: "creating a held group", call: func(f *awsfake.Scheduler) error { return create(f, "dev-a") },
			want: func(err error) bool { return is[*schedulertypes.ConflictException](err) }},
		{name: "creating an absent group", call: func(f *awsfake.Scheduler) error {
			if err := create(f, "dev-b"); err != nil {
				return err
			}
			return get(f, "dev-b")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.call(awsfake.NewScheduler("dev-a"))
			switch {
			case c.want == nil && err != nil:
				t.Errorf("got %v, want success", err)
			case c.want != nil && !c.want(err):
				t.Errorf("got %v, want the refusal Scheduler answers with", err)
			}
		})
	}
}

// TestSchedulerTagsWhatSchedulerTags: tags are read and set by the group's
// ARN, an ARN naming no schedule group is invalid, one naming a group that
// does not exist is not found, and setting a tag replaces that key alone.
func TestSchedulerTagsWhatSchedulerTags(t *testing.T) {
	ctx := context.Background()
	tag := func(k, v string) schedulertypes.Tag {
		return schedulertypes.Tag{Key: aws.String(k), Value: aws.String(v)}
	}
	list := func(f *awsfake.Scheduler, arn string) ([]schedulertypes.Tag, error) {
		out, err := f.ListTagsForResource(ctx, &scheduler.ListTagsForResourceInput{ResourceArn: aws.String(arn)})
		if err != nil {
			return nil, err
		}
		return out.Tags, nil
	}
	set := func(f *awsfake.Scheduler, arn string, tags ...schedulertypes.Tag) error {
		_, err := f.TagResource(ctx, &scheduler.TagResourceInput{ResourceArn: aws.String(arn), Tags: tags})
		return err
	}
	invalid := func(err error) bool { return is[*schedulertypes.ValidationException](err) }
	notFound := func(err error) bool { return is[*schedulertypes.ResourceNotFoundException](err) }

	t.Run("refusals", func(t *testing.T) {
		f := awsfake.NewScheduler("dev-a")
		for _, c := range []struct {
			name string
			err  error
			want func(error) bool
		}{
			{"listing by a schedule ARN", func() error {
				_, err := list(f, "arn:aws:scheduler:"+awsfake.DefaultRegion+":"+awsfake.DefaultAccountID+":schedule/dev-a/nudge")
				return err
			}(), invalid},
			{"listing an absent group", func() error { _, err := list(f, awsfake.ScheduleGroupARN("dev-b")); return err }(), notFound},
			{"tagging an absent group", set(f, awsfake.ScheduleGroupARN("dev-b"), tag("k", "v")), notFound},
			{"tagging by a name", set(f, "dev-a", tag("k", "v")), invalid},
		} {
			if !c.want(c.err) {
				t.Errorf("%s: got %v, want the refusal Scheduler answers with", c.name, c.err)
			}
		}
	})

	t.Run("a created group reads back its tags, and tagging replaces one key", func(t *testing.T) {
		f := awsfake.NewScheduler()
		created, err := f.CreateScheduleGroup(ctx, &scheduler.CreateScheduleGroupInput{
			Name: aws.String("dev-a"),
			Tags: []schedulertypes.Tag{tag("PlatformId", "a"), tag("Owner", "team")},
		})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		got, err := f.GetScheduleGroup(ctx, &scheduler.GetScheduleGroupInput{Name: aws.String("dev-a")})
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		arn := aws.ToString(got.Arn)
		if arn != aws.ToString(created.ScheduleGroupArn) || arn != awsfake.ScheduleGroupARN("dev-a") {
			t.Fatalf("create returned %q and get %q; both must be the group's ARN", aws.ToString(created.ScheduleGroupArn), arn)
		}
		if err := set(f, arn, tag("PlatformId", "dev-a"), tag("ManagedBy", "op")); err != nil {
			t.Fatalf("tag: %v", err)
		}
		tags, err := list(f, arn)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		held := map[string]string{}
		for _, tg := range tags {
			held[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
		if len(held) != 3 || held["PlatformId"] != "dev-a" || held["Owner"] != "team" || held["ManagedBy"] != "op" {
			t.Errorf("tagging must replace the keys it names and keep the rest, got %v", held)
		}
	})
}
