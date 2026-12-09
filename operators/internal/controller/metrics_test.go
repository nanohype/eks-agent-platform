/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"reflect"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Every reason is exported at zero before any read is counted, so a rule's
// increase() sees the first one. Read from a fresh counter, through what a
// registry exports: WithLabelValues would create the series it reads, and the
// package's other tests count reads on the registered one.
func TestBaselineGuardrailUnreadableTotalExportsEveryReasonAtZero(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(newBaselineGuardrailUnreadableTotal().vec)
	want := map[string]float64{"read_failed": 0, "not_applicable": 0}
	if got := exportedReasons(t, reg); !reflect.DeepEqual(got, want) {
		t.Errorf("a new counter exports %v before any read, want %v", got, want)
	}
}

// The operator's registry exports every reason of the counter the reasons are
// counted on, whatever has been counted so far: nothing but the constructor
// creates a series on it, so a series exported is one it started with, and a
// counter registered in its place would export none.
func TestTheRegisteredBaselineCounterExportsEveryReason(t *testing.T) {
	got := exportedReasons(t, ctrlmetrics.Registry)
	if _, ok := got["read_failed"]; !ok || len(got) != 2 {
		t.Errorf("the operator's registry exports reasons %v, want read_failed and not_applicable", got)
	}
	if _, ok := got["not_applicable"]; !ok {
		t.Errorf("the operator's registry exports reasons %v, want read_failed and not_applicable", got)
	}
}

// exportedReasons is each reason agents_baseline_guardrail_unreadable_total
// exports from g, with its value, read through what g gathers rather than
// WithLabelValues, which would create the series it reads.
func exportedReasons(t *testing.T, g prometheus.Gatherer) map[string]float64 {
	t.Helper()
	families, err := g.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	exported := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "agents_baseline_guardrail_unreadable_total" {
			continue
		}
		for _, series := range family.GetMetric() {
			for _, label := range series.GetLabel() {
				if label.GetName() == "reason" {
					exported[label.GetValue()] = series.GetCounter().GetValue()
				}
			}
		}
	}
	return exported
}

// TestForgetPlatformSeries: a deleted Platform leaves none of its series
// behind, and another Platform's series stay.
func TestForgetPlatformSeries(t *testing.T) {
	vecs := map[string]*prometheus.CounterVec{
		"agents_schedule_group_tags_unconverged_total": scheduleGroupTagsUnconvergedTotal,
		"agents_eval_identity_unbound_total":           evalIdentityUnboundTotal,
	}
	before := map[string]int{}
	for name, vec := range vecs {
		vec.WithLabelValues("tenants", "gone").Inc()
		vec.WithLabelValues("tenants", "kept").Inc()
		before[name] = testutil.CollectAndCount(vec)
	}
	t.Cleanup(func() { forgetPlatformSeries("tenants", "kept") })

	forgetPlatformSeries("tenants", "gone")

	for name, vec := range vecs {
		if got := testutil.CollectAndCount(vec); got != before[name]-1 {
			t.Errorf("%s: %d series after forgetting one Platform, want %d", name, got, before[name]-1)
		}
		if got := testutil.ToFloat64(vec.WithLabelValues("tenants", "kept")); got != 1 {
			t.Errorf("%s: the other Platform's count went to %v, want 1", name, got)
		}
	}
}
