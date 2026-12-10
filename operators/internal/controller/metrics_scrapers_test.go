/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/intstr"
)

// The list reads back as written: order kept, pod labels and ports kept, a
// port by number or by name, and an entry with none left with none.
func TestParseTenantMetricsScrapersReadsTheListAsWritten(t *testing.T) {
	got, err := ParseTenantMetricsScrapers(` [
		{"namespace": "monitoring", "podLabels": {}},
		{"namespace": "otel-agent", "podLabels": {"app.kubernetes.io/name": "otel-agent", "tier": ""}, "ports": [19001, "metrics"]}
	] `)
	if full, err := ParseTenantMetricsScrapers(`[{"namespace": "otel-agent", "ports": [9000, "p1", 9002, "p3", 9004, "p5", 9006, "p7", 9008, "p9", 9010, "p11", 9012, "p13", 9014, "p15"]}]`); err != nil || len(full[0].Ports) != maxScraperPorts {
		t.Errorf("an entry with %d ports: %v, %v; want it read", maxScraperPorts, full, err)
	}
	if err != nil {
		t.Fatalf("ParseTenantMetricsScrapers: %v", err)
	}
	want := []MetricsScraper{
		{Namespace: "monitoring", PodLabels: map[string]string{}},
		{
			Namespace: "otel-agent",
			PodLabels: map[string]string{"app.kubernetes.io/name": "otel-agent", "tier": ""},
			Ports:     []intstr.IntOrString{intstr.FromInt32(19001), intstr.FromString("metrics")},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseTenantMetricsScrapers = %+v, want %+v", got, want)
	}
}

// Every list that would admit other than what it says is refused, each for
// its own reason. The reason is checked, not just the refusal: a list refused
// for the wrong reason passes the moment that other reason is fixed.
func TestParseTenantMetricsScrapersRefusesWhatItCannotRenderAsWritten(t *testing.T) {
	for _, tc := range []struct {
		name, raw, reason string
	}{
		{"an empty array admits no scraper", `[]`, "names no scraper"},
		{"null admits no scraper", `null`, "names no scraper"},
		{"nothing at all", ``, "not a JSON array"},
		{"an object rather than a list", `{"namespace": "monitoring"}`, "not a JSON array"},
		{"a list of names rather than entries", `["monitoring"]`, "not a JSON array"},
		{"a misspelt podLabels would admit the whole namespace", `[{"namespace": "otel-agent", "podLabel": {"app": "otel-agent"}}]`, `unknown field "podLabel"`},
		{"a second array after the first", `[{"namespace": "a"}] [{"namespace": "b"}]`, "more follows it"},
		{"trailing text", `[{"namespace": "a"}] x`, "more follows it"},
		{"no namespace", `[{"podLabels": {"app": "otel-agent"}}]`, "tenantMetricsScrapers[0].namespace"},
		{"a namespace that is not a DNS-1123 label", `[{"namespace": "monitoring"}, {"namespace": "Otel_Agent"}]`, `tenantMetricsScrapers[1].namespace: Invalid value: "Otel_Agent"`},
		{"a label value the API server refuses", `[{"namespace": "otel-agent", "podLabels": {"app": "otel agent"}}]`, `tenantMetricsScrapers[0].podLabels: Invalid value: "otel agent"`},
		{"a label key the API server refuses", `[{"namespace": "otel-agent", "podLabels": {"app name": "otel-agent"}}]`, `Invalid value: "app name"`},
		{"an empty ports list, which a NetworkPolicy reads as every port", `[{"namespace": "otel-agent", "ports": []}]`, "tenantMetricsScrapers[0].ports: Invalid value"},
		{"ports: null, which decodes as no list and so as every port", `[{"namespace": "otel-agent", "ports": null}]`, "tenantMetricsScrapers[0].ports: Invalid value: null"},
		{"Ports: null, matched as encoding/json matches a field", `[{"namespace": "monitoring"}, {"namespace": "otel-agent", "Ports": null}]`, "tenantMetricsScrapers[1].ports: Invalid value: null"},
		{"more than 16 ports", `[{"namespace": "otel-agent", "ports": [9000,9001,9002,9003,9004,9005,9006,9007,9008,9009,9010,9011,9012,9013,9014,9015,9016]}]`, "tenantMetricsScrapers[0].ports: Too many: 17: must have at most 16 items"},
		{"port 0", `[{"namespace": "otel-agent", "ports": [9090, 0]}]`, `tenantMetricsScrapers[0].ports[1]: Invalid value: "0"`},
		{"a port above 65535", `[{"namespace": "otel-agent", "ports": [65536]}]`, `tenantMetricsScrapers[0].ports[0]: Invalid value: "65536"`},
		{"a port name with a capital", `[{"namespace": "otel-agent", "ports": ["Metrics"]}]`, `tenantMetricsScrapers[0].ports[0]: Invalid value: "Metrics"`},
		{"a number written as a name", `[{"namespace": "otel-agent", "ports": ["9090"]}]`, `tenantMetricsScrapers[0].ports[0]: Invalid value: "9090"`},
		{"a port name longer than 15 characters", `[{"namespace": "otel-agent", "ports": ["prometheus-metrics"]}]`, `Invalid value: "prometheus-metrics"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseTenantMetricsScrapers(tc.raw)
			if err == nil {
				t.Fatalf("ParseTenantMetricsScrapers(%q) = %+v, want it refused", tc.raw, got)
			}
			if !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("ParseTenantMetricsScrapers(%q) refused it with %q, want a refusal naming %q", tc.raw, err, tc.reason)
			}
		})
	}
}
