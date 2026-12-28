/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// MetricsScraper names the pods admitted to scrape the workloads in every
// Platform namespace: the pods in Namespace that carry every label in
// PodLabels, on the TCP ports in Ports. An entry with no PodLabels admits every
// pod in its namespace, and one with no Ports admits them on every port.
//
// The shape of the operator chart's networkPolicy.metricsScrapers, which
// admits scrapers to the operator's own metrics port, with Ports added, since
// a tenant's metrics ports are its own. The chart renders
// networkPolicy.tenantMetricsScrapers, in this shape, as
// --tenant-metrics-scrapers.
type MetricsScraper struct {
	Namespace string               `json:"namespace"`
	PodLabels map[string]string    `json:"podLabels,omitempty"`
	Ports     []intstr.IntOrString `json:"ports,omitempty"`
}

// ParseTenantMetricsScrapers reads --tenant-metrics-scrapers, a JSON array of
// MetricsScraper, and refuses a list that admits other than what it says:
//
//   - an empty array, or null, which admits no scraper, so every series from
//     every Platform namespace stops arriving: the quiet workload
//     ensureTenantIngressPolicy's comment warns of;
//   - a field the shape does not have, since a misspelt podLabels decodes as
//     no labels and admits every pod in the namespace;
//   - a namespace that is not a DNS-1123 label, which no namespace can have,
//     so its peer would admit nothing and the scrapes it was meant for would
//     be refused without a word;
//   - a pod label the API server refuses, which would fail every Platform's
//     reconcile at the NetworkPolicy write rather than once, here, at startup;
//   - an empty ports list, which a NetworkPolicy reads as every port, the
//     opposite of what an empty list says, and ports: null, which decodes as
//     no list at all; an entry admits every port by leaving ports out;
//   - more than maxScraperPorts ports;
//   - a port that is neither a number from 1 to 65535 nor a port name the API
//     server takes, which would fail every Platform's reconcile the same way.
func ParseTenantMetricsScrapers(raw string) ([]MetricsScraper, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var scrapers []MetricsScraper
	if err := dec.Decode(&scrapers); err != nil {
		return nil, fmt.Errorf("not a JSON array of {namespace, podLabels, ports} objects: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, errors.New("not a single JSON array: more follows it")
	}
	if len(scrapers) == 0 {
		return nil, errors.New("names no scraper, so every Platform namespace would refuse every metrics scrape")
	}
	// The list decoded as objects, so it decodes as raw fields too. A ports set
	// to null decodes as no list, which reads as every port, so it is found here.
	var fields []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return nil, fmt.Errorf("not a JSON array of objects: %w", err) //coverage:ignore unreachable — the same text decoded above as a list of objects
	}
	var errs field.ErrorList
	for i, s := range scrapers {
		entry := field.NewPath("tenantMetricsScrapers").Index(i)
		for key, value := range fields[i] {
			// encoding/json matches a field's name without regard to case.
			if strings.EqualFold(key, "ports") && string(value) == "null" {
				errs = append(errs, field.Invalid(entry.Child("ports"), nil, "null admits every port; leave ports out to say so"))
			}
		}
		for _, msg := range validation.IsDNS1123Label(s.Namespace) {
			errs = append(errs, field.Invalid(entry.Child("namespace"), s.Namespace, msg))
		}
		errs = append(errs, metav1validation.ValidateLabels(s.PodLabels, entry.Child("podLabels"))...)
		errs = append(errs, validateScraperPorts(s.Ports, entry.Child("ports"))...)
	}
	if err := errs.ToAggregate(); err != nil {
		return nil, err
	}
	return scrapers, nil
}

// maxScraperPorts caps the ports one scraper entry may list, as the chart's
// schema does, like the operator's other lists the chart passes.
const maxScraperPorts = 16

// validateScraperPorts refuses an empty ports list, one longer than
// maxScraperPorts, and any port the API server would refuse in a NetworkPolicy:
// a number outside 1 to 65535, or a name that is not an IANA service name. A
// ports list left out is valid: every port.
func validateScraperPorts(ports []intstr.IntOrString, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	if ports != nil && len(ports) == 0 {
		errs = append(errs, field.Invalid(path, ports, "an empty ports list admits every port; leave ports out to say so"))
	}
	if len(ports) > maxScraperPorts {
		errs = append(errs, field.TooMany(path, len(ports), maxScraperPorts))
	}
	for i, port := range ports {
		var msgs []string
		if port.Type == intstr.Int {
			msgs = validation.IsValidPortNum(port.IntValue())
		} else {
			msgs = validation.IsValidPortName(port.StrVal)
		}
		for _, msg := range msgs {
			errs = append(errs, field.Invalid(path.Index(i), port.String(), msg))
		}
	}
	return errs
}

// scraperRules renders the metrics-scrape rules: one, from every scraper that
// lists no ports, on every port; then one per scraper that lists ports, on
// just those. A rule admits a source only on its own ports, so a scraper with
// ports cannot share a rule with one that has none without narrowing it. No
// scrapers, no rule: a rule with no source admits every source.
func scraperRules(scrapers []MetricsScraper) []networkingv1.NetworkPolicyIngressRule {
	var everyPort []networkingv1.NetworkPolicyPeer
	var rules []networkingv1.NetworkPolicyIngressRule
	tcp := corev1.ProtocolTCP
	for _, s := range scrapers {
		if len(s.Ports) == 0 {
			everyPort = append(everyPort, scraperPeer(s))
			continue
		}
		rule := networkingv1.NetworkPolicyIngressRule{From: []networkingv1.NetworkPolicyPeer{scraperPeer(s)}}
		for _, port := range s.Ports {
			rule.Ports = append(rule.Ports, networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: &port})
		}
		rules = append(rules, rule)
	}
	if len(everyPort) > 0 {
		rules = append([]networkingv1.NetworkPolicyIngressRule{{From: everyPort}}, rules...)
	}
	return rules
}

// scraperPeer renders one scraper as one peer. A peer carrying both selectors
// admits the pods that match both, which is what an entry with podLabels
// means. Two peers, one per selector, would admit the pods that match either,
// and so every pod in the namespace.
func scraperPeer(s MetricsScraper) networkingv1.NetworkPolicyPeer {
	peer := networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": s.Namespace},
		},
	}
	if len(s.PodLabels) > 0 {
		peer.PodSelector = &metav1.LabelSelector{MatchLabels: maps.Clone(s.PodLabels)}
	}
	return peer
}
