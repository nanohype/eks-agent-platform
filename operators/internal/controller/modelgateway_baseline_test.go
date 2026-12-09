/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/log"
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

// publish changes what the next read answers, and ends any failure.
func (b *baselineSource) publish(id, version string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.id, b.version, b.err = id, version, nil
}

func (b *baselineSource) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

// baselineLog is a logr.LogSink that records each line baseline() logs, Info
// and Error alike, as its level, message and key-value pairs.
type baselineLog struct {
	lines *[]string
}

func (s baselineLog) Init(logr.RuntimeInfo) {}
func (s baselineLog) Enabled(int) bool      { return true }
func (s baselineLog) Info(_ int, msg string, kv ...any) {
	*s.lines = append(*s.lines, fmt.Sprintf("info: %s %v", msg, kv))
}
func (s baselineLog) Error(_ error, msg string, kv ...any) {
	*s.lines = append(*s.lines, fmt.Sprintf("error: %s %v", msg, kv))
}
func (s baselineLog) WithValues(...any) logr.LogSink { return s }
func (s baselineLog) WithName(string) logr.LogSink   { return s }

// loggedContext is a context whose logger records into the returned lines.
func loggedContext() (context.Context, *[]string) {
	lines := []string{}
	return log.IntoContext(context.Background(), logr.New(baselineLog{lines: &lines})), &lines
}

// changed is the line baseline() logs when a read finds a new baseline.
func changed(id, version, previousID, previousVersion string) string {
	return fmt.Sprintf("info: the cluster's baseline guardrail changed; each gateway takes it on its next pass "+
		"[guardrailID %s guardrailVersion %s previousGuardrailID %s previousGuardrailVersion %s]",
		id, version, previousID, previousVersion)
}

// unreadableCounts is agents_baseline_guardrail_unreadable_total for each reason.
func unreadableCounts() [2]float64 {
	return [2]float64{
		testutil.ToFloat64(baselineGuardrailUnreadableTotal.WithLabelValues(baselineReadFailed)),
		testutil.ToFloat64(baselineGuardrailUnreadableTotal.WithLabelValues(baselineNotApplicable)),
	}
}

// within is how long a test waits on another goroutine before it fails rather
// than hangs the package's run.
const within = 10 * time.Second

// receive is the next value from ch, failing the test if none comes within.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(within):
		t.Fatalf("%s did not happen within %v", what, within)
		var zero T
		return zero
	}
}

// waitFor waits for wg, failing the test if it does not finish within.
func waitFor(t *testing.T, wg *sync.WaitGroup, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	receive(t, done, what)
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
// reads again and takes what landing-zone published since. Each read that
// finds a new baseline logs the change once, and one that finds the same
// baseline logs nothing.
func TestBaselineIsReadOnTheFirstPassThenOncePerInterval(t *testing.T) {
	clk := clocktesting.NewFakeClock(baselineStart)
	src := &baselineSource{id: "gr-1", version: "2"}
	r := &ModelGatewayReconciler{GuardrailID: "gr-1", GuardrailVersion: "1", ResolveBaseline: src.resolve, Clock: clk}
	ctx, lines := loggedContext()

	if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "2"}) || src.count() != 1 {
		t.Fatalf("first pass: baseline %+v after %d reads, want version 2 after 1", got, src.count())
	}
	src.publish("gr-2", "1")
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
	clk.Step(baselineRereadInterval)
	if got := r.baseline(ctx); got != (guardrail{id: "gr-2", version: "1"}) || src.count() != 3 {
		t.Fatalf("an unchanged read: baseline %+v after %d reads, want gr-2 version 1 after 3", got, src.count())
	}

	want := []string{changed("gr-1", "2", "gr-1", "1"), changed("gr-2", "1", "gr-1", "2")}
	if !reflect.DeepEqual(*lines, want) {
		t.Errorf("logged %q, want exactly %q", *lines, want)
	}
}

// TestBaselineKeepsTheLastValueWhenAReadFails: a failed read serves the value
// read last rather than failing the pass, is logged and counted once, does not
// put a read on every pass after it, and is tried again an interval later.
func TestBaselineKeepsTheLastValueWhenAReadFails(t *testing.T) {
	clk := clocktesting.NewFakeClock(baselineStart)
	src := &baselineSource{err: errors.New("ThrottlingException")}
	r := &ModelGatewayReconciler{GuardrailID: "gr-1", GuardrailVersion: "3", ResolveBaseline: src.resolve, Clock: clk}
	ctx, lines := loggedContext()
	before := testutil.ToFloat64(baselineGuardrailUnreadableTotal.WithLabelValues(baselineReadFailed))

	for range 2 {
		if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "3"}) || src.count() != 1 {
			t.Fatalf("failed read: baseline %+v after %d reads, want the startup value after 1", got, src.count())
		}
	}
	if got := testutil.ToFloat64(baselineGuardrailUnreadableTotal.WithLabelValues(baselineReadFailed)) - before; got != 1 {
		t.Errorf("a failed read counted %v times, want once", got)
	}
	src.publish("gr-1", "4")
	clk.Step(baselineRereadInterval)
	if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "4"}) || src.count() != 2 {
		t.Fatalf("next read: baseline %+v after %d reads, want version 4 after 2", got, src.count())
	}
	if got := testutil.ToFloat64(baselineGuardrailUnreadableTotal.WithLabelValues(baselineReadFailed)) - before; got != 1 {
		t.Errorf("a read that succeeds was counted: %v failures counted, want 1", got)
	}

	want := []string{
		"error: could not read the cluster's baseline guardrail; routes keep the one read last " +
			"[guardrailID gr-1 guardrailVersion 3 retryAfter 5m0s]",
		changed("gr-1", "4", "gr-1", "3"),
	}
	if !reflect.DeepEqual(*lines, want) {
		t.Errorf("logged %q, want exactly %q", *lines, want)
	}
}

// TestEveryReasonBaselineCountsIsOneTheCounterStartsWith: driven through a
// failed read and a read that finds no guardrail a route can carry, the
// registered counter exports no reason baselineUnreadableReasons leaves out,
// so every reason baseline() counts is exported at zero before its first
// event. A reason counted and not listed would be the gap the list closes.
func TestEveryReasonBaselineCountsIsOneTheCounterStartsWith(t *testing.T) {
	clk := clocktesting.NewFakeClock(baselineStart)
	src := &baselineSource{err: errors.New("ThrottlingException")}
	r := &ModelGatewayReconciler{GuardrailID: "gr-1", GuardrailVersion: "3", ResolveBaseline: src.resolve, Clock: clk}
	ctx, _ := loggedContext()
	before := unreadableCounts()

	r.baseline(ctx)
	src.publish("", "")
	clk.Step(baselineRereadInterval)
	r.baseline(ctx)

	if got := unreadableCounts(); got[0] != before[0]+1 || got[1] != before[1]+1 {
		t.Fatalf("counts went from %v to %v, want one more of each reason", before, got)
	}
	listed := map[string]bool{}
	for _, reason := range baselineUnreadableReasons {
		listed[reason] = true
	}
	for reason := range exportedReasons(t, baselineGuardrailUnreadableTotal) {
		if !listed[reason] {
			t.Errorf("baseline() counts reason %q, which baselineUnreadableReasons does not list, so it is not exported until its first event", reason)
		}
	}
}

// TestBaselineReadCutShortByShutdownIsNotAFailure: a read that fails because
// the pass's own context ended, as it does when the operator stops, serves the
// value read last and is neither logged nor counted. Nothing about SSM failed.
func TestBaselineReadCutShortByShutdownIsNotAFailure(t *testing.T) {
	ctx, lines := loggedContext()
	ctx, stop := context.WithCancel(ctx)
	r := &ModelGatewayReconciler{
		GuardrailID: "gr-1", GuardrailVersion: "3", Clock: clocktesting.NewFakeClock(baselineStart),
		ResolveBaseline: func(readCtx context.Context) (string, string, error) {
			stop()
			return "", "", readCtx.Err()
		},
	}
	before := unreadableCounts()

	if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "3"}) {
		t.Fatalf("baseline = %+v, want the value read last", got)
	}
	if got := unreadableCounts(); got != before {
		t.Errorf("a read cut short by shutdown was counted: %v, then %v", before, got)
	}
	if len(*lines) != 0 {
		t.Errorf("a read cut short by shutdown logged %q, want nothing", *lines)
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
// passes running beside it serve the value they find and do not read. Passes
// still running while the read stores its answer serve the old value or the
// new one, never anything else, which under -race also holds the store and
// those reads to the lock. Once the read is in, every pass serves what it read.
func TestBaselineIsReadOnceByPassesRunningTogether(t *testing.T) {
	var reads atomic.Int32
	reading, release := make(chan struct{}), make(chan struct{})
	r := &ModelGatewayReconciler{
		GuardrailID: "gr-1", GuardrailVersion: "1", Clock: clocktesting.NewFakeClock(baselineStart),
		ResolveBaseline: func(context.Context) (string, string, error) {
			if reads.Add(1) == 1 {
				close(reading)
			}
			select {
			case <-release:
			case <-time.After(within):
				t.Error("the read was never released")
			}
			return "gr-1", "2", nil
		},
	}
	ctx := context.Background()
	old, read := guardrail{id: "gr-1", version: "1"}, guardrail{id: "gr-1", version: "2"}

	first := make(chan guardrail)
	go func() { first <- r.baseline(ctx) }()
	receive(t, reading, "the first pass's read")
	served := make([]guardrail, 8)
	var wg sync.WaitGroup
	for i := range served {
		wg.Go(func() { served[i] = r.baseline(ctx) })
	}
	waitFor(t, &wg, "the passes beside the read")
	for i, got := range served {
		if got != old {
			t.Errorf("pass %d during the read: baseline %+v, want the value read last", i, got)
		}
	}

	stop := make(chan struct{})
	strays := make(chan guardrail, 1)
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got := r.baseline(ctx); got != old && got != read {
					select {
					case strays <- got:
					default:
					}
				}
			}
		})
	}
	close(release)
	if got := receive(t, first, "the reading pass"); got != read {
		t.Errorf("the reading pass: baseline %+v, want version 2", got)
	}
	close(stop)
	waitFor(t, &wg, "the passes beside the store")
	select {
	case got := <-strays:
		t.Errorf("a pass beside the store served %+v, neither the old baseline nor the one read", got)
	default:
	}

	if got := r.baseline(ctx); got != read {
		t.Errorf("after the read: baseline %+v, want version 2", got)
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

// TestBaselineKeepsAnApplicableGuardrailWhenSSMHoldsNone: once the reconciler
// holds a baseline a route can carry, a read that finds none keeps it, so no
// read takes the guardrail off the routes. Each such read is logged and counted
// as not_applicable. A different applicable baseline still replaces it.
func TestBaselineKeepsAnApplicableGuardrailWhenSSMHoldsNone(t *testing.T) {
	for _, tc := range []struct {
		name, id, version string
	}{
		{"the keys not found or empty", "", ""},
		{"an id with no version", "gr-1", ""},
		{"a version with no id", "", "3"},
		{"a version that is not a number", "gr-1", "DRAFT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktesting.NewFakeClock(baselineStart)
			src := &baselineSource{id: tc.id, version: tc.version}
			r := &ModelGatewayReconciler{GuardrailID: "gr-1", GuardrailVersion: "2", ResolveBaseline: src.resolve, Clock: clk}
			ctx, lines := loggedContext()
			before := unreadableCounts()

			for range 2 {
				if got := r.baseline(ctx); got != (guardrail{id: "gr-1", version: "2"}) {
					t.Fatalf("baseline = %+v, want gr-1 version 2 kept", got)
				}
				clk.Step(baselineRereadInterval)
			}
			after := unreadableCounts()
			if after[0] != before[0] || after[1]-before[1] != 2 {
				t.Errorf("counts (read_failed, not_applicable) went from %v to %v, want two not_applicable", before, after)
			}
			want := fmt.Sprintf("error: the cluster's baseline guardrail in SSM is not one a route can carry; routes keep the one read last "+
				"[foundGuardrailID %s foundGuardrailVersion %s guardrailID gr-1 guardrailVersion 2]", tc.id, tc.version)
			if len(*lines) != 2 || (*lines)[0] != want || (*lines)[1] != want {
				t.Errorf("logged %q, want %q twice", *lines, want)
			}

			src.publish("gr-2", "1")
			if got := r.baseline(ctx); got != (guardrail{id: "gr-2", version: "1"}) {
				t.Errorf("an applicable baseline after: baseline %+v, want gr-2 version 1", got)
			}
		})
	}
}

// TestBaselineBeforeOneIsApplicableTakesWhatSSMHolds: a reconciler that holds
// no applicable baseline, as one started with none published does, takes
// whatever a read finds, partial or empty, and counts nothing.
func TestBaselineBeforeOneIsApplicableTakesWhatSSMHolds(t *testing.T) {
	clk := clocktesting.NewFakeClock(baselineStart)
	src := &baselineSource{id: "gr-1"}
	r := &ModelGatewayReconciler{ResolveBaseline: src.resolve, Clock: clk}
	before := unreadableCounts()

	for _, step := range []struct {
		id, version string
	}{{"gr-1", ""}, {"", ""}, {"gr-1", "DRAFT"}, {"gr-1", "4"}} {
		src.publish(step.id, step.version)
		if got := r.baseline(context.Background()); got != (guardrail{id: step.id, version: step.version}) {
			t.Fatalf("SSM holds (%q, %q): baseline %+v, want it taken", step.id, step.version, got)
		}
		clk.Step(baselineRereadInterval)
	}
	if got := unreadableCounts(); got != before {
		t.Errorf("reads before an applicable baseline were counted: %v, then %v", before, got)
	}
}

// TestAPassRendersTheBaselineItReads: a version landing-zone publishes after
// startup reaches the routes on the pass that reads it, and a later read that
// finds the baseline withdrawn leaves the routes carrying it. A reconciler that
// never held an applicable baseline renders each route without one, and names
// each as one no guardrail resolves for (gapNoGuardrail).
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
	carried := map[string]string{guardrailIDHeader: "baseline-gr", guardrailVersionHeader: "2"}

	if _, err := r.reconcileSelf(ctx, twoRouteGateway()); err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	rules := renderedRouteRules(t, cl)
	for _, route := range []string{"chat", "cheap"} {
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); !reflect.DeepEqual(got, carried) {
			t.Errorf("route %s after the read: headers %v, want %v", route, got, carried)
		}
	}

	src.publish("", "")
	clk.Step(baselineRereadInterval)
	res, err := r.reconcileSelf(ctx, twoRouteGateway())
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	if len(res.unguarded) != 0 {
		t.Errorf("a withdrawn baseline after one was applied: unguarded %v, want none", res.unguarded)
	}
	rules = renderedRouteRules(t, cl)
	for _, route := range []string{"chat", "cheap"} {
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); !reflect.DeepEqual(got, carried) {
			t.Errorf("route %s after the baseline was withdrawn: headers %v, want %v kept", route, got, carried)
		}
	}

	fresh := readyPlatform(t, s)
	none := &ModelGatewayReconciler{
		Client: fresh, Scheme: s, Region: "us-west-2",
		ResolveBaseline: (&baselineSource{}).resolve, Clock: clocktesting.NewFakeClock(baselineStart),
	}
	res, err = none.reconcileSelf(ctx, twoRouteGateway())
	if err != nil {
		t.Fatalf("reconcileSelf: %v", err)
	}
	if want := []unguardedRoute{{route: "chat", gap: gapNoGuardrail}, {route: "cheap", gap: gapNoGuardrail}}; !reflect.DeepEqual(res.unguarded, want) {
		t.Errorf("no baseline ever published: unguarded %v, want %v", res.unguarded, want)
	}
	rules = renderedRouteRules(t, fresh)
	for _, route := range []string{"chat", "cheap"} {
		if got := backendRefHeaders(t, ruleFor(t, rules, route)); len(got) != 0 {
			t.Errorf("route %s with no baseline ever published: headers %v, want none", route, got)
		}
	}
}
