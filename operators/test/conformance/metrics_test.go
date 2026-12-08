/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package conformance

import (
	"testing"

	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// platformCounter reads a counter the operator keeps per Platform from its
// metrics registry, and whether the registry holds a series for the Platform.
func platformCounter(t *testing.T, metric string, p *platformv1alpha1.Platform) (float64, bool) {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather the operator's metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != metric {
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
