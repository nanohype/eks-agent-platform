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
