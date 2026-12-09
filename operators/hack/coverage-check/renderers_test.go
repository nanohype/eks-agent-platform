/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// moduleRoot is the operators module, two directories above this package.
const moduleRoot = "../.."

// rbacAPIPath is the import path whose RBAC object types grant Kubernetes
// permissions when a file constructs them.
const rbacAPIPath = "k8s.io/api/rbac/v1"

// rbacGrantTypes are the rbac/v1 types whose construction grants or binds a
// permission.
var rbacGrantTypes = map[string]bool{
	"PolicyRule":         true,
	"Role":               true,
	"ClusterRole":        true,
	"RoleBinding":        true,
	"ClusterRoleBinding": true,
}

// iamPolicyVersion is the policy-language version every IAM, KMS and S3 policy
// document carries.
const iamPolicyVersion = `"2012-10-17"`

// policyDocumentTypes are the internal/controller types the operator's IAM
// policy documents are assembled from.
var policyDocumentTypes = map[string]bool{
	"policyDocument":  true,
	"policyStatement": true,
}

// minRenderers sits below the number of authorization renderers under
// internal/, so a walk that stops finding them fails instead of passing over
// files it never judged. It does not prove each shape is still recognised:
// TestRendersAuthorization_RecognisesEachShape does.
const minRenderers = 8

// rendersAuthorization reports whether a parsed file contains a shape that
// builds an authorization document: a composite literal of an rbac/v1 grant
// type or of a policy document type, or the IAM policy-language version
// literal.
func rendersAuthorization(file *ast.File) bool {
	rbacAliases := map[string]bool{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != rbacAPIPath {
			continue
		}
		if imp.Name != nil {
			rbacAliases[imp.Name.Name] = true
		} else {
			rbacAliases["v1"] = true
		}
	}

	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING && x.Value == iamPolicyVersion {
				found = true
			}
		case *ast.CompositeLit:
			found = isAuthorizationType(x.Type, rbacAliases)
		}
		return !found
	})
	return found
}

// isAuthorizationType reports whether a composite literal's type is, or is a
// slice or map of, an RBAC grant type or a policy document type.
func isAuthorizationType(expr ast.Expr, rbacAliases map[string]bool) bool {
	switch t := expr.(type) {
	case *ast.ArrayType:
		return isAuthorizationType(t.Elt, rbacAliases)
	case *ast.MapType:
		return isAuthorizationType(t.Value, rbacAliases)
	case *ast.StarExpr:
		return isAuthorizationType(t.X, rbacAliases)
	case *ast.Ident:
		return policyDocumentTypes[t.Name]
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		return ok && rbacAliases[pkg.Name] && rbacGrantTypes[t.Sel.Name]
	}
	return false
}

// authorizationRenderers walks internal/ and returns the module-relative path
// of every non-test Go file that renders an authorization document, plus the
// number of files it parsed.
func authorizationRenderers(t *testing.T) ([]string, int) {
	t.Helper()
	return internalFilesWhere(t, func(_ string, file *ast.File) bool { return rendersAuthorization(file) })
}

// internalFilesWhere walks internal/ and returns the module-relative path of
// every non-test Go file match accepts, plus the number of files it parsed.
// match is given each file's package import path along with the file.
func internalFilesWhere(t *testing.T, match func(pkgPath string, file *ast.File) bool) ([]string, int) {
	t.Helper()
	module := modulePath(t)
	fset := token.NewFileSet()
	var renderers []string
	examined := 0
	root := filepath.Join(moduleRoot, "internal")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		examined++
		rel, err := filepath.Rel(moduleRoot, path)
		if err != nil {
			return err
		}
		if match(module+"/"+filepath.ToSlash(filepath.Dir(rel)), file) {
			renderers = append(renderers, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(renderers)
	return renderers, examined
}

// TestAuthorizationRenderersCarryTheFileFloor holds every file under internal/
// that rendersAuthorization detects at a 100% file floor.
func TestAuthorizationRenderersCarryTheFileFloor(t *testing.T) {
	renderers, examined := authorizationRenderers(t)
	if examined == 0 {
		t.Fatal("parsed no Go files under internal/; the walk found nothing to judge")
	}
	if len(renderers) < minRenderers {
		t.Fatalf("found %d authorization renderers in %d files, below the floor of %d: check the walk root and rendersAuthorization",
			len(renderers), examined, minRenderers)
	}
	for _, path := range renderers {
		floor, ok := floors.fileFloors[path]
		if !ok {
			t.Errorf("%s renders an authorization document and has no fileFloors entry; add it at 100", path)
			continue
		}
		if floor != 100 {
			t.Errorf("%s renders an authorization document and is floored at %.0f, not 100", path, floor)
		}
	}
	t.Logf("%d authorization renderers in %d files examined under internal/", len(renderers), examined)
}

// TestFileFloorsNameFilesThatExist fails on a fileFloors entry whose file is
// gone, since the gate cannot measure a file that does not exist.
func TestFileFloorsNameFilesThatExist(t *testing.T) {
	if len(floors.fileFloors) == 0 {
		t.Fatal("fileFloors is empty")
	}
	for path := range floors.fileFloors {
		if _, err := os.Stat(filepath.Join(moduleRoot, filepath.FromSlash(path))); err != nil {
			t.Errorf("fileFloors names %s: %v", path, err)
		}
	}
}

// TestRendersAuthorization_RecognisesEachShape proves the detector can see
// every shape it claims to, and passes a file that only reads RBAC.
func TestRendersAuthorization_RecognisesEachShape(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"rbac rule under an alias", `package x
import rbacv1 "k8s.io/api/rbac/v1"
var _ = []rbacv1.PolicyRule{{Verbs: []string{"get"}}}`, true},
		{"rbac binding under the default name", `package x
import "k8s.io/api/rbac/v1"
var _ = &v1.ClusterRoleBinding{}`, true},
		{"policy version literal", `package x
var _ = map[string]any{"Version": "2012-10-17"}`, true},
		{"policy statement slice", `package x
type policyStatement struct{}
var _ = []policyStatement{{}}`, true},
		{"rbac read only", `package x
import rbacv1 "k8s.io/api/rbac/v1"
func f(r *rbacv1.ClusterRole) int { return len(r.Rules) }`, false},
		{"same type name from another package", `package x
import other "example.com/other"
var _ = other.ClusterRole{}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "x.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := rendersAuthorization(file); got != tc.want {
				t.Errorf("rendersAuthorization = %v, want %v", got, tc.want)
			}
		})
	}
}

// guardrailFields are the backend-reference fields Envoy AI Gateway reads a
// model route's guardrail from: the request headers InvokeModel reads, and the
// request body that Converse reads and an InvokeModel route's removal edits.
var guardrailFields = map[string]bool{
	"headerMutation": true,
	"bodyMutation":   true,
}

// stringConstants holds the string constants a module declares at package
// level: package import path, then constant name, then value.
type stringConstants map[string]map[string]string

// appliesGuardrail reports whether a parsed file writes a backend reference's
// header or body mutation, the place a model route's guardrail is set: an
// assignment to a map index, or a composite-literal key, naming either field.
// The field may be named by a string literal, by a constant the file's own
// package (pkgPath) declares, or by one a package it imports declares, when
// consts holds that package. A constant from outside consts is not resolved.
func appliesGuardrail(file *ast.File, pkgPath string, consts stringConstants) bool {
	imported := importedPackages(file)
	isField := func(expr ast.Expr) bool {
		value, ok := stringValue(expr, pkgPath, imported, consts)
		return ok && guardrailFields[value]
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				if ix, ok := lhs.(*ast.IndexExpr); ok && isField(ix.Index) {
					found = true
				}
			}
		case *ast.KeyValueExpr:
			found = isField(x.Key)
		}
		return !found
	})
	return found
}

// stringValue is the string an expression names, when it is a string literal
// or a constant consts holds: an identifier from the file's own package, or a
// selector on a package the file imports.
func stringValue(expr ast.Expr, pkgPath string, imported map[string]string, consts stringConstants) (string, bool) {
	switch x := expr.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(x.Value)
		return value, err == nil
	case *ast.Ident:
		value, ok := consts[pkgPath][x.Name]
		return value, ok
	case *ast.SelectorExpr:
		pkg, ok := x.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		value, ok := consts[imported[pkg.Name]][x.Sel.Name]
		return value, ok
	}
	return "", false
}

// importedPackages maps each name a file refers to an imported package by,
// its alias or the last element of its path, to the package's import path.
func importedPackages(file *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = path
	}
	return out
}

// moduleStringConstants parses every non-test Go file in the module and
// returns the string constants each package declares at package level.
func moduleStringConstants(t *testing.T) stringConstants {
	t.Helper()
	module := modulePath(t)
	fset := token.NewFileSet()
	consts := stringConstants{}
	err := filepath.WalkDir(moduleRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != moduleRoot && (name == "testdata" || name == "bin" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(moduleRoot, filepath.Dir(path))
		if err != nil {
			return err
		}
		pkgPath := module
		if rel != "." {
			pkgPath += "/" + filepath.ToSlash(rel)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if value, ok := stringValue(vs.Values[i], "", nil, nil); ok {
						if consts[pkgPath] == nil {
							consts[pkgPath] = map[string]string{}
						}
						consts[pkgPath][name.Name] = value
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", moduleRoot, err)
	}
	return consts
}

// modulePath is the import path the module's go.mod declares.
func modulePath(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(moduleRoot, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(path)
		}
	}
	t.Fatal("go.mod declares no module path")
	return ""
}

// TestGuardrailAppliersCarryTheFileFloor holds every file under internal/ that
// appliesGuardrail detects at a 100% file floor. The model gateway reconciler
// writes both fields, so a walk that finds none has stopped recognising it.
func TestGuardrailAppliersCarryTheFileFloor(t *testing.T) {
	consts := moduleStringConstants(t)
	appliers, examined := internalFilesWhere(t, func(pkgPath string, file *ast.File) bool {
		return appliesGuardrail(file, pkgPath, consts)
	})
	if examined == 0 {
		t.Fatal("parsed no Go files under internal/; the walk found nothing to judge")
	}
	if len(appliers) == 0 {
		t.Fatalf("found no file writing a backend reference's header or body mutation in %d files: check the walk root and appliesGuardrail", examined)
	}
	for _, path := range appliers {
		floor, ok := floors.fileFloors[path]
		if !ok {
			t.Errorf("%s applies a model route's guardrail and has no fileFloors entry; add it at 100", path)
			continue
		}
		if floor != 100 {
			t.Errorf("%s applies a model route's guardrail and is floored at %.0f, not 100", path, floor)
		}
	}
	t.Logf("%d guardrail appliers in %d files examined under internal/", len(appliers), examined)
}

// TestAppliesGuardrail_RecognisesEachShape proves the detector sees both
// shapes of a write, whether the field is named by a literal, by a constant of
// the file's package or by one an imported package declares, and passes a file
// that only reads the fields or writes another one.
func TestAppliesGuardrail_RecognisesEachShape(t *testing.T) {
	consts := stringConstants{
		"example.com/x":      {"header": "headerMutation", "override": "modelNameOverride"},
		"example.com/fields": {"Body": "bodyMutation"},
	}
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"header mutation set on a map", `package x
func f(ref map[string]any) { ref["headerMutation"] = map[string]any{} }`, true},
		{"body mutation in a literal", `package x
var _ = map[string]any{"bodyMutation": map[string]any{}}`, true},
		{"header mutation in a raw string", "package x\nfunc f(ref map[string]any) { ref[`headerMutation`] = 1 }", true},
		{"header mutation through the package's constant", `package x
func f(ref map[string]any) { ref[header] = map[string]any{} }`, true},
		{"body mutation through an imported constant", `package x
import "example.com/fields"
var _ = map[string]any{fields.Body: map[string]any{}}`, true},
		{"body mutation through an aliased import", `package x
import f "example.com/fields"
var _ = map[string]any{f.Body: map[string]any{}}`, true},
		{"body mutation only read", `package x
func f(ref map[string]any) any { return ref["bodyMutation"] }`, false},
		{"another backend field set", `package x
func f(ref map[string]any) { ref["modelNameOverride"] = "m" }`, false},
		{"another field through a constant", `package x
func f(ref map[string]any) { ref[override] = "m" }`, false},
		{"a constant the index does not hold", `package x
func f(ref map[string]any) { ref[unknown] = 1 }`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "x.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := appliesGuardrail(file, "example.com/x", consts); got != tc.want {
				t.Errorf("appliesGuardrail = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestModuleStringConstants_ReadsTheReconcilersConstants holds the index to the
// module's own source: the model gateway reconciler declares its header names
// as string constants, so an index without them has stopped reading the module.
func TestModuleStringConstants_ReadsTheReconcilersConstants(t *testing.T) {
	consts := moduleStringConstants(t)
	controller := modulePath(t) + "/internal/controller"
	if got := consts[controller]["guardrailVersionHeader"]; got != "X-Amzn-Bedrock-GuardrailVersion" {
		t.Errorf("guardrailVersionHeader in %s = %q, want X-Amzn-Bedrock-GuardrailVersion", controller, got)
	}
}
