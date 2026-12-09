/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Every reason is exported at zero before any read is counted, so a rule's
// increase() sees the first one. Read from a fresh counter, built the way the
// registered one is, and through what it exports: WithLabelValues would create
// the series it reads, and the package's other tests count reads on the
// registered one.
func TestBaselineGuardrailUnreadableTotalExportsEveryReasonAtZero(t *testing.T) {
	exported := exportedReasons(t, newBaselineGuardrailUnreadableTotal())
	if len(exported) != len(baselineUnreadableReasons) {
		t.Errorf("the counter exports reasons %v before any read, want each of %v", exported, baselineUnreadableReasons)
	}
	for _, reason := range baselineUnreadableReasons {
		if value, ok := exported[reason]; !ok || value != 0 {
			t.Errorf("reason %q exports %v (present: %v) before any read, want 0", reason, value, ok)
		}
	}
}

// exportedReasons is each reason a counter exports, with its value, read
// through a registry of its own rather than WithLabelValues, which would create
// the series it reads.
func exportedReasons(t *testing.T, vec *prometheus.CounterVec) map[string]float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(vec)
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	exported := map[string]float64{}
	for _, family := range families {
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
