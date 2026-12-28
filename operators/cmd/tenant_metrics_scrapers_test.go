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
	f := parseMain(t)
	var parsed string
	ast.Inspect(f, func(n ast.Node) bool {
		if n, ok := n.(*ast.AssignStmt); ok && len(n.Rhs) == 1 && len(n.Lhs) > 0 {
			if call, ok := n.Rhs[0].(*ast.CallExpr); ok {
				if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "tenantMetricsScrapersFrom" {
					if id, ok := n.Lhs[0].(*ast.Ident); ok {
						parsed = id.Name
					}
				}
			}
		}
		return true
	})
	if parsed == "" {
		t.Fatal("main.go assigns tenantMetricsScrapersFrom's result to nothing this test can find")
	}
	if n := assignments(f, parsed); n != 1 {
		t.Errorf("main.go assigns %s %d times, want once, as it is parsed", parsed, n)
	}
	assertBuiltWith(t, f, "PlatformReconciler", "TenantMetricsScrapers", parsed)
}

// parseMain reads main.go's syntax, for what main hands on and no test can run.
func parseMain(t *testing.T) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	return f
}

// assignments counts how often a file assigns a variable, or the field of anything that
// has one of that name.
func assignments(f *ast.File, name string) int {
	n := 0
	ast.Inspect(f, func(node ast.Node) bool {
		if assign, ok := node.(*ast.AssignStmt); ok {
			for _, to := range assign.Lhs {
				switch to := to.(type) {
				case *ast.Ident:
					if to.Name == name {
						n++
					}
				case *ast.SelectorExpr:
					if to.Sel.Name == name {
						n++
					}
				}
			}
		}
		return true
	})
	return n
}

// assertBuiltWith holds main.go to building a reconciler once, with a field taken from
// the variable given, and to setting that field nowhere else.
func assertBuiltWith(t *testing.T, f *ast.File, reconciler, field, variable string) {
	t.Helper()
	var given []ast.Expr
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if sel, ok := lit.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == reconciler {
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if key, ok := kv.Key.(*ast.Ident); ok && key.Name == field {
						given = append(given, kv.Value)
					}
				}
			}
		}
		return true
	})
	if len(given) != 1 {
		t.Fatalf("main.go builds the %s with %d %s field(s), want exactly 1", reconciler, len(given), field)
	}
	if id, ok := given[0].(*ast.Ident); !ok || id.Name != variable {
		t.Errorf("the %s is built with %s from %T, want %q", reconciler, field, given[0], variable)
	}
	if n := assignments(f, field); n != 0 {
		t.Errorf("main.go sets %s %d more time(s) after it builds the reconcilers", field, n)
	}
}
