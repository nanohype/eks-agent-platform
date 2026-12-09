/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clocktesting "k8s.io/utils/clock/testing"
)

// baselineStart is when the baseline tests' fake clocks start.
var baselineStart = time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)

// baselineSource stands in for the SSM read main.go wires into
// ResolveBaseline: it answers the baseline it holds, or its error, and counts
// the reads.
type baselineSource struct {
	mu          sync.Mutex
	id, version string
	err         error
	reads       int
}

func (b *baselineSource) resolve(context.Context) (string, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads++
	return b.id, b.version, b.err
}

// publish changes what the next read answers.
func (b *baselineSource) publish(id, version string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.id, b.version, b.err = id, version, err
}

func (b *baselineSource) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

// TestBaselineWithoutAResolverIsTheStartupValue: with no SSM to read, as in
// envtest, every pass serves the baseline the reconciler was given.
func TestBaselineWithoutAResolverIsTheStartupValue(t *testing.T) {
	r := &ModelGatewayReconciler{GuardrailID: "gr-1", GuardrailVersion: "3", Clock: clocktesting.NewFakeClock(baselineStart)}
	for range 2 {
		if got := r.baseline(context.Background()); got != (guardrail{id: "gr-1", version: "3"}) {
			t.Fatalf("baseline = %+v, want the startup value", got)
		}
	}
}

// TestBaselineIsReadOnTheFirstPassThenOncePerInterval: the first pass reads
// SSM, since the startup value can be old by then, and the passes after serve
// what it read until baselineRereadInterval is out. The first pass after that
// reads again and takes what landing-zone published since.
func TestBaselineIsReadOnTheFirstPassThenOncePerInterval(t *testing.T) {
	clk := clocktesting.NewFakeClock(baselineStart)
	src := &baselineSource{id: "gr-1", version: "2"}
	r := &ModelGatewayReconciler{GuardrailID: "gr-1", GuardrailVersion: "1", ResolveBaseline: src.resolve, Clock: clk}
	ctx := context.Background()

	if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "2"}) || src.count() != 1 {
		t.Fatalf("first pass: baseline %+v after %d reads, want version 2 after 1", got, src.count())
	}
	src.publish("gr-2", "1", nil)
	clk.Step(baselineRereadInterval - time.Nanosecond)
	if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "2"}) || src.count() != 1 {
		t.Fatalf("inside the interval: baseline %+v after %d reads, want the value read last, unread", got, src.count())
	}
	clk.Step(time.Nanosecond)
	if got := r.baseline(ctx); got != (guardrail{id: "gr-2", version: "1"}) || src.count() != 2 {
		t.Fatalf("at the interval: baseline %+v after %d reads, want gr-2 version 1 after 2", got, src.count())
	}
	if got := r.baseline(ctx); got != (guardrail{id: "gr-2", version: "1"}) || src.count() != 2 {
		t.Fatalf("after the re-read: baseline %+v after %d reads, want gr-2 version 1, unread", got, src.count())
	}
}

// TestBaselineKeepsTheLastValueWhenAReadFails: a failed read serves the value
// read last rather than failing the pass, does not put a read on every pass
// after it, and is tried again an interval later.
func TestBaselineKeepsTheLastValueWhenAReadFails(t *testing.T) {
	clk := clocktesting.NewFakeClock(baselineStart)
	src := &baselineSource{err: errors.New("ThrottlingException")}
	r := &ModelGatewayReconciler{GuardrailID: "gr-1", GuardrailVersion: "3", ResolveBaseline: src.resolve, Clock: clk}
	ctx := context.Background()

	for range 2 {
		if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "3"}) || src.count() != 1 {
			t.Fatalf("failed read: baseline %+v after %d reads, want the startup value after 1", got, src.count())
		}
	}
	src.publish("gr-1", "4", nil)
	clk.Step(baselineRereadInterval)
	if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "4"}) || src.count() != 2 {
		t.Fatalf("next read: baseline %+v after %d reads, want version 4 after 2", got, src.count())
	}
}

// TestBaselineReadIsBounded: a read runs under baselineReadTimeout, which ends
// before the next read is due, so two reads never race to store their answers.
func TestBaselineReadIsBounded(t *testing.T) {
	if baselineReadTimeout >= baselineRereadInterval {
		t.Fatalf("a read may run %v, past the %v before the next is due", baselineReadTimeout, baselineRereadInterval)
	}
	var remaining time.Duration
	var bounded bool
	r := &ModelGatewayReconciler{ResolveBaseline: func(ctx context.Context) (string, string, error) {
		var deadline time.Time
		deadline, bounded = ctx.Deadline()
		remaining = time.Until(deadline)
		return "", "", nil
	}}
	r.baseline(context.Background())
	if !bounded || remaining <= 0 || remaining > baselineReadTimeout {
		t.Fatalf("the read's context: bounded %v with %v left, want a deadline within %v", bounded, remaining, baselineReadTimeout)
	}
}

// TestBaselineIsReadOnceByPassesRunningTogether: while one pass reads, the
// passes running beside it serve the value they find and do not read, and
// once the read is in, every pass serves what it read.
func TestBaselineIsReadOnceByPassesRunningTogether(t *testing.T) {
	var reads atomic.Int32
	reading, release := make(chan struct{}), make(chan struct{})
	r := &ModelGatewayReconciler{
		GuardrailID: "gr-1", GuardrailVersion: "1", Clock: clocktesting.NewFakeClock(baselineStart),
		ResolveBaseline: func(context.Context) (string, string, error) {
			if reads.Add(1) == 1 {
				close(reading)
			}
			<-release
			return "gr-1", "2", nil
		},
	}
	ctx := context.Background()

	first := make(chan guardrail)
	go func() { first <- r.baseline(ctx) }()
	<-reading
	served := make([]guardrail, 8)
	var wg sync.WaitGroup
	for i := range served {
		wg.Go(func() { served[i] = r.baseline(ctx) })
	}
	wg.Wait()
	for i, got := range served {
		if got != (guardrail{id: "gr-1", version: "1"}) {
			t.Errorf("pass %d during the read: baseline %+v, want the value read last", i, got)
		}
	}
	close(release)
	if got := <-first; got != (guardrail{id: "gr-1", version: "2"}) {
		t.Errorf("the reading pass: baseline %+v, want version 2", got)
	}
	if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "2"}) {
		t.Errorf("after the read: baseline %+v, want version 2", got)
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

// TestAPassRendersTheBaselineItReads: a version landing-zone publishes after
// startup reaches the routes on the pass that reads it, and a baseline it
// withdraws leaves them, with each route then named on GuardrailUnenforced.
func TestAPassRendersTheBaselineItReads(t *testing.T) {
	s := mgwScheme(t)
	cl := readyPlatform(t, s)
	clk := clocktesting.NewFakeClock(baselineStart)
	src := &baselineSource{id: "baseline-gr", version: "2"}
	r := &ModelGatewayReconciler{
		Client: cl, Scheme: s, Region: "us-west-2",
		GuardrailID: "baseline-gr", GuardrailVersion: "1",
		ResolveBaseline: src.resolve, Clock: clk,
	}
	ctx := context.Background()

	if _, err := r.reconcileSelf(ctx, twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	rules := renderedRouteRules(t, cl)
	for _, route := range []string{"chat", "cheap"} {
		want := map[string]string{guardrailIDHeader: "baseline-gr", guardrailVersionHeader: "2"}
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); !reflect.DeepEqual(got, want) {
			t.Errorf("route %s after the read: headers %v, want %v", route, got, want)
		}
	}

	src.publish("", "", nil)
	clk.Step(baselineRereadInterval)
	res, err := r.reconcileSelf(ctx, twoRouteGateway())
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	if want := []unguardedRoute{{route: "chat", gap: gapNoGuardrail}, {route: "cheap", gap: gapNoGuardrail}}; !reflect.DeepEqual(res.unguarded, want) {
		t.Errorf("a withdrawn baseline: unguarded %v, want %v", res.unguarded, want)
	}
	rules = renderedRouteRules(t, cl)
	for _, route := range []string{"chat", "cheap"} {
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); len(got) != 0 {
			t.Errorf("route %s after the baseline was withdrawn: headers %v, want none", route, got)
		}
	}
}
