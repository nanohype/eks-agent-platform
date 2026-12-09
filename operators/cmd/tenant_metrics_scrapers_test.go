/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/nanohype/eks-agent-platform/operators/internal/controller"
)

// An unset flag admits every pod in the monitoring namespace, as the chart's
// default does.
func TestUnsetTenantMetricsScrapersAdmitTheMonitoringNamespace(t *testing.T) {
	got, err := tenantMetricsScrapersFrom("")
	if err != nil {
		t.Fatalf("tenantMetricsScrapersFrom(\"\"): %v", err)
	}
	if want := []controller.MetricsScraper{{Namespace: "monitoring"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("tenantMetricsScrapersFrom(\"\") = %+v, want %+v", got, want)
	}
}

// A list given is the list used, and an empty one is refused rather than
// read as unset: unset has a default, and an empty list is a choice to admit
// no scraper.
func TestTenantMetricsScrapersGivenAreTheOnesUsed(t *testing.T) {
	got, err := tenantMetricsScrapersFrom(`[{"namespace":"otel-agent"}]`)
	if err != nil {
		t.Fatalf("tenantMetricsScrapersFrom: %v", err)
	}
	if want := []controller.MetricsScraper{{Namespace: "otel-agent"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("tenantMetricsScrapersFrom = %+v, want %+v", got, want)
	}
	if got, err := tenantMetricsScrapersFrom(`[]`); err == nil {
		t.Errorf("tenantMetricsScrapersFrom(`[]`) = %+v, want it refused", got)
	}
}

// The chart's default and the binary's are one list. The chart always passes
// the flag, so its default is what a cluster runs; the binary's is what a run
// without the chart gets. Either moving alone changes what one of the two
// admits.
func TestTheChartAndTheBinaryDefaultToTheSameScrapers(t *testing.T) {
	// operators/cmd → repo root → charts/operator/values.yaml
	body, err := os.ReadFile(filepath.Join("..", "..", "charts", "operator", "values.yaml"))
	if err != nil {
		t.Fatalf("read the chart's values: %v", err)
	}
	var values struct {
		NetworkPolicy struct {
			TenantMetricsScrapers json.RawMessage `json:"tenantMetricsScrapers"`
		} `json:"networkPolicy"`
	}
	if err := yaml.Unmarshal(body, &values); err != nil {
		t.Fatalf("parse the chart's values: %v", err)
	}
	if len(values.NetworkPolicy.TenantMetricsScrapers) == 0 {
		t.Fatal("the chart's values set no networkPolicy.tenantMetricsScrapers")
	}
	chart, err := tenantMetricsScrapersFrom(string(values.NetworkPolicy.TenantMetricsScrapers))
	if err != nil {
		t.Fatalf("the chart's default does not parse: %v", err)
	}
	binary, err := tenantMetricsScrapersFrom("")
	if err != nil {
		t.Fatalf("the binary's default does not parse: %v", err)
	}
	// Compared as the policy renders them, where no pod labels and an empty map
	// of them are the same peer.
	same := slices.EqualFunc(chart, binary, func(c, b controller.MetricsScraper) bool {
		return c.Namespace == b.Namespace && maps.Equal(c.PodLabels, b.PodLabels)
	})
	if !same {
		t.Errorf("the chart defaults to %+v and the binary to %s", chart, defaultTenantMetricsScrapers)
	}
}

// The list main parses is the one the Platform reconciler is built with.
// Dropping the field from the reconciler's literal leaves the parsed list
// unused, which vet refuses, but handing the reconciler anything else does
// not, and every Platform namespace would then admit whatever that is. Read
// from main.go's syntax, since main cannot be run here.
func TestTheParsedScrapersReachThePlatformReconciler(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var parsed string
	var given []ast.Expr
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if len(n.Rhs) == 1 && len(n.Lhs) > 0 {
				if call, ok := n.Rhs[0].(*ast.CallExpr); ok {
					if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "tenantMetricsScrapersFrom" {
						if id, ok := n.Lhs[0].(*ast.Ident); ok {
							parsed = id.Name
						}
					}
				}
			}
		case *ast.CompositeLit:
			if sel, ok := n.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "PlatformReconciler" {
				for _, elt := range n.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "TenantMetricsScrapers" {
							given = append(given, kv.Value)
						}
					}
				}
			}
		}
		return true
	})
	if parsed == "" {
		t.Fatal("main.go assigns tenantMetricsScrapersFrom's result to nothing this test can find")
	}
	if len(given) != 1 {
		t.Fatalf("main.go builds the PlatformReconciler with %d TenantMetricsScrapers field(s), want exactly 1", len(given))
	}
	if id, ok := given[0].(*ast.Ident); !ok || id.Name != parsed {
		t.Errorf("the PlatformReconciler is built with TenantMetricsScrapers from %T, want the list main parsed into %q", given[0], parsed)
	}
}
