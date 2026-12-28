/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package main

import (
	"go/ast"
	"go/token"
	"strconv"
	"testing"
)

// The network engine decides which of two sets of policies the operator writes. A
// reconciler built without one writes the kubernetes engine's, whatever the flag says,
// and on a Cilium cluster those keep every tenant pod from its credentials. The region
// is what a fleet's Cilium policy names AWS services in, and with none it opens no
// service. So each reaches the reconcilers that read it from the flag it is given by.
func TestTheNetworkEngineAndRegionReachTheReconcilers(t *testing.T) {
	f := parseMain(t)
	engine, region := flagVariable(t, f, "network-engine"), flagVariable(t, f, "region")
	assertBuiltWith(t, f, "PlatformReconciler", "NetworkEngine", engine)
	assertBuiltWith(t, f, "AgentFleetReconciler", "NetworkEngine", engine)
	assertBuiltWith(t, f, "AgentFleetReconciler", "Region", region)
}

// flagVariable is the variable main.go reads a string flag into.
func flagVariable(t *testing.T, f *ast.File, name string) string {
	t.Helper()
	variable := ""
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		if fn, ok := call.Fun.(*ast.SelectorExpr); !ok || fn.Sel.Name != "StringVar" {
			return true
		}
		flag, ok := call.Args[1].(*ast.BasicLit)
		if !ok {
			return true
		}
		if value, err := strconv.Unquote(flag.Value); err != nil || value != name {
			return true
		}
		if into, ok := call.Args[0].(*ast.UnaryExpr); ok && into.Op == token.AND {
			if id, ok := into.X.(*ast.Ident); ok {
				variable = id.Name
			}
		}
		return true
	})
	if variable == "" {
		t.Fatalf("main.go reads the %s flag into nothing this test can find", name)
	}
	return variable
}
