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

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// MetricsScraper names the pods admitted to scrape the workloads in every
// Platform namespace: the pods in Namespace that carry every label in
// PodLabels. An entry with no PodLabels admits every pod in its namespace.
//
// The shape of the operator chart's networkPolicy.metricsScrapers, which
// admits scrapers to the operator's own metrics port. The chart renders
// networkPolicy.tenantMetricsScrapers, in this shape, as
// --tenant-metrics-scrapers.
type MetricsScraper struct {
	Namespace string            `json:"namespace"`
	PodLabels map[string]string `json:"podLabels,omitempty"`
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
//     reconcile at the NetworkPolicy write rather than once, here, at startup.
func ParseTenantMetricsScrapers(raw string) ([]MetricsScraper, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var scrapers []MetricsScraper
	if err := dec.Decode(&scrapers); err != nil {
		return nil, fmt.Errorf("not a JSON array of {namespace, podLabels} objects: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, errors.New("not a single JSON array: more follows it")
	}
	if len(scrapers) == 0 {
		return nil, errors.New("names no scraper, so every Platform namespace would refuse every metrics scrape")
	}
	var errs field.ErrorList
	for i, s := range scrapers {
		entry := field.NewPath("tenantMetricsScrapers").Index(i)
		for _, msg := range validation.IsDNS1123Label(s.Namespace) {
			errs = append(errs, field.Invalid(entry.Child("namespace"), s.Namespace, msg))
		}
		errs = append(errs, metav1validation.ValidateLabels(s.PodLabels, entry.Child("podLabels"))...)
	}
	if err := errs.ToAggregate(); err != nil {
		return nil, err
	}
	return scrapers, nil
}

// scraperPeers renders one peer per scraper. A peer carrying both selectors
// admits the pods that match both, which is what an entry with podLabels
// means. Two peers, one per selector, would admit the pods that match either,
// and so every pod in the namespace.
func scraperPeers(scrapers []MetricsScraper) []networkingv1.NetworkPolicyPeer {
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(scrapers))
	for _, s := range scrapers {
		peer := networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": s.Namespace},
			},
		}
		if len(s.PodLabels) > 0 {
			peer.PodSelector = &metav1.LabelSelector{MatchLabels: maps.Clone(s.PodLabels)}
		}
		peers = append(peers, peer)
	}
	return peers
}
