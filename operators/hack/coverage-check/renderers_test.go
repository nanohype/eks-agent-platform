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
	"reflect"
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

// networkingAPIPath is the import path whose NetworkPolicy types admit traffic
// when a file constructs them.
const networkingAPIPath = "k8s.io/api/networking/v1"

// networkAdmissionTypes are the networking/v1 types a NetworkPolicy's admission
// is built from: its spec, its rules, their peers and ports, and an address
// block. NetworkPolicy itself is not among them, since a reconciler deletes a
// policy by building one that names it and admits nothing.
var networkAdmissionTypes = map[string]bool{
	"NetworkPolicySpec":        true,
	"NetworkPolicyIngressRule": true,
	"NetworkPolicyEgressRule":  true,
	"NetworkPolicyPeer":        true,
	"NetworkPolicyPort":        true,
	"IPBlock":                  true,
}

// ciliumEndpointSelector is the key a CiliumNetworkPolicy's spec selects the
// endpoints it admits traffic for by. The operator builds those policies as
// unstructured maps, so a file that renders one names this key where a typed
// render would name a type.
const ciliumEndpointSelector = "endpointSelector"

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
const minRenderers = 14

// rendersAuthorization reports whether a parsed file contains a shape that
// builds an authorization document: a composite literal of an rbac/v1 grant
// type, of a policy document type or of a networking/v1 admission type; the
// IAM policy-language version literal; or a CiliumNetworkPolicy's endpoint
// selector written as a map key, in a literal or by assignment, whether the key
// is named by a literal or by any constant expression scope.stringValue reads.
func rendersAuthorization(file *ast.File, pkgPath string, consts stringConstants) bool {
	sc := newScope(file, pkgPath, consts)
	isSelector := func(expr ast.Expr) bool {
		value, ok := sc.stringValue(expr)
		return ok && value == ciliumEndpointSelector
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
			found = isAuthorizationType(x.Type, sc)
		case *ast.KeyValueExpr:
			found = isSelector(x.Key)
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				if ix, ok := lhs.(*ast.IndexExpr); ok && isSelector(ix.Index) {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// isAuthorizationType reports whether a composite literal's type is, or is a
// slice or map of, an RBAC grant type, a policy document type or a
// networking/v1 admission type. The two APIs' types are read through the
// file's imports as the scope reads them: by alias, by the path's last
// element, or with no qualifier from a dot import.
func isAuthorizationType(expr ast.Expr, sc scope) bool {
	isAPIType := func(path, name string) bool {
		switch path {
		case rbacAPIPath:
			return rbacGrantTypes[name]
		case networkingAPIPath:
			return networkAdmissionTypes[name]
		}
		return false
	}
	switch t := expr.(type) {
	case *ast.ArrayType:
		return isAuthorizationType(t.Elt, sc)
	case *ast.MapType:
		return isAuthorizationType(t.Value, sc)
	case *ast.StarExpr:
		return isAuthorizationType(t.X, sc)
	case *ast.Ident:
		if policyDocumentTypes[t.Name] {
			return true
		}
		for _, path := range sc.dotted {
			if isAPIType(path, t.Name) {
				return true
			}
		}
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		return ok && isAPIType(sc.imported[pkg.Name], t.Sel.Name)
	}
	return false
}

// authorizationRenderers walks internal/ and returns the module-relative path
// of every non-test Go file that renders an authorization document, plus the
// number of files it parsed.
func authorizationRenderers(t *testing.T) ([]string, int) {
	t.Helper()
	consts := moduleStringConstants(t)
	return internalFilesWhere(t, func(pkgPath string, file *ast.File) bool {
		return rendersAuthorization(file, pkgPath, consts)
	})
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
// that rendersAuthorization detects at a 100% file floor: each renderer of an
// IAM, KMS or S3 policy, of Kubernetes RBAC, or of a network policy of either
// engine.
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
// every shape it claims to, and passes a file that only reads RBAC or a
// network policy, or builds a NetworkPolicy to delete it.
func TestRendersAuthorization_RecognisesEachShape(t *testing.T) {
	consts := stringConstants{
		"example.com/x":      {"selector": "endpointSelector"},
		"example.com/cilium": {"Selector": "endpointSelector"},
	}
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
		{"network policy rule under an alias", `package x
import netv1 "k8s.io/api/networking/v1"
var _ = []netv1.NetworkPolicyIngressRule{{}}`, true},
		{"network policy peer under the default name", `package x
import "k8s.io/api/networking/v1"
var _ = v1.NetworkPolicyPeer{}`, true},
		{"network policy spec", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = networkingv1.NetworkPolicySpec{}`, true},
		{"network policy egress rule", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = []networkingv1.NetworkPolicyEgressRule{{}}`, true},
		{"network policy port", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = networkingv1.NetworkPolicyPort{}`, true},
		{"network policy peer through a dot import", `package x
import . "k8s.io/api/networking/v1"
var _ = NetworkPolicyPeer{}`, true},
		{"an address block", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = &networkingv1.IPBlock{CIDR: "169.254.170.23/32"}`, true},
		{"a network policy built to delete it", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = &networkingv1.NetworkPolicy{}`, false},
		{"network policy read only", `package x
import networkingv1 "k8s.io/api/networking/v1"
func f(np *networkingv1.NetworkPolicy) int { return len(np.Spec.Egress) }`, false},
		{"same networking type name from another package", `package x
import other "example.com/other"
var _ = other.NetworkPolicyPeer{}`, false},
		{"cilium endpoint selector in a literal", `package x
var _ = map[string]any{"endpointSelector": map[string]any{}}`, true},
		{"cilium endpoint selector set on a map", `package x
func f(spec map[string]any) { spec["endpointSelector"] = map[string]any{} }`, true},
		{"cilium endpoint selector through the package's constant", `package x
var _ = map[string]any{selector: map[string]any{}}`, true},
		{"cilium endpoint selector through an imported constant", `package x
import "example.com/cilium"
func f(spec map[string]any) { spec[cilium.Selector] = 1 }`, true},
		{"cilium endpoint selector only read", `package x
func f(spec map[string]any) any { return spec["endpointSelector"] }`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "x.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := rendersAuthorization(file, "example.com/x", consts); got != tc.want {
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
// The field may be named by any constant expression scope.stringValue reads:
// a literal, a constant consts holds for the file's own package (pkgPath) or
// for a package it imports, and a conversion or concatenation of those.
func appliesGuardrail(file *ast.File, pkgPath string, consts stringConstants) bool {
	sc := newScope(file, pkgPath, consts)
	isField := func(expr ast.Expr) bool {
		value, ok := sc.stringValue(expr)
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

// scope is what a file's names resolve against: its own package, the packages
// it imports by name and those it dot-imports, and the module's constants.
type scope struct {
	pkgPath  string
	imported map[string]string
	dotted   []string
	consts   stringConstants
}

// newScope reads a file's imports. An import is named by its alias or by the
// last element of its path; a blank import names nothing.
func newScope(file *ast.File, pkgPath string, consts stringConstants) scope {
	sc := scope{pkgPath: pkgPath, imported: map[string]string{}, consts: consts}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch name {
		case "_":
		case ".":
			sc.dotted = append(sc.dotted, path)
		default:
			sc.imported[name] = path
		}
	}
	return sc
}

// stringValue is the string a constant expression spells out: a string
// literal, a constant the scope's index holds (by its bare name in the file's
// own package or a dot-imported one, or as pkg.Name), a parenthesised one, a
// concatenation of two, or a conversion of one. A call to len, cap, real or
// imag is not a conversion, and yields no string.
func (sc scope) stringValue(expr ast.Expr) (string, bool) {
	switch x := expr.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		value, err := strconv.Unquote(x.Value)
		return value, err == nil
	case *ast.ParenExpr:
		return sc.stringValue(x.X)
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		left, ok := sc.stringValue(x.X)
		if !ok {
			return "", false
		}
		right, ok := sc.stringValue(x.Y)
		return left + right, ok
	case *ast.CallExpr:
		if len(x.Args) != 1 {
			return "", false
		}
		if fn, ok := x.Fun.(*ast.Ident); ok && (fn.Name == "len" || fn.Name == "cap" || fn.Name == "real" || fn.Name == "imag") {
			return "", false
		}
		return sc.stringValue(x.Args[0])
	case *ast.Ident:
		if value, ok := sc.consts[sc.pkgPath][x.Name]; ok {
			return value, true
		}
		for _, path := range sc.dotted {
			if value, ok := sc.consts[path][x.Name]; ok {
				return value, true
			}
		}
	case *ast.SelectorExpr:
		if pkg, ok := x.X.(*ast.Ident); ok {
			value, ok := sc.consts[sc.imported[pkg.Name]][x.Sel.Name]
			return value, ok
		}
	}
	return "", false
}

// packageFile is a parsed file and the import path of its package.
type packageFile struct {
	pkgPath string
	file    *ast.File
}

// indexStringConstants returns every package-level constant whose value
// stringValue can read, across files. A spec with no values takes its const
// block's preceding ones, as Go repeats them. A constant defined from another
// is resolved once that one is, in whatever file or order it is declared; one
// whose value comes from outside the files, or is not a string, is left out.
func indexStringConstants(files []packageFile) stringConstants {
	type pending struct {
		sc   scope
		name string
		expr ast.Expr
	}
	consts := stringConstants{}
	var todo []pending
	for _, f := range files {
		sc := newScope(f.file, f.pkgPath, consts)
		for _, decl := range f.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			var repeated []ast.Expr
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				values := vs.Values
				if len(values) == 0 {
					values = repeated
				} else {
					repeated = values
				}
				for i, name := range vs.Names {
					if i < len(values) && name.Name != "_" {
						todo = append(todo, pending{sc: sc, name: name.Name, expr: values[i]})
					}
				}
			}
		}
	}
	for progress := true; progress; {
		progress = false
		rest := todo[:0]
		for _, p := range todo {
			value, ok := p.sc.stringValue(p.expr)
			if !ok {
				rest = append(rest, p)
				continue
			}
			if consts[p.sc.pkgPath] == nil {
				consts[p.sc.pkgPath] = map[string]string{}
			}
			consts[p.sc.pkgPath][p.name] = value
			progress = true
		}
		todo = rest
	}
	return consts
}

// moduleStringConstants indexes the string constants of every non-test Go file
// in the module, outside testdata, bin and hidden directories.
func moduleStringConstants(t *testing.T) stringConstants {
	t.Helper()
	module := modulePath(t)
	fset := token.NewFileSet()
	var files []packageFile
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
		files = append(files, packageFile{pkgPath: pkgPath, file: file})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", moduleRoot, err)
	}
	return indexStringConstants(files)
}

// modulePath is the import path the module's go.mod declares, unquoted when
// go.mod quotes it.
func modulePath(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(moduleRoot, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		path, ok := strings.CutPrefix(strings.TrimSpace(line), "module ")
		if !ok {
			continue
		}
		path = strings.TrimSpace(path)
		if unquoted, err := strconv.Unquote(path); err == nil {
			path = unquoted
		}
		return path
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
		{"body mutation through a dot import", `package x
import . "example.com/fields"
var _ = map[string]any{Body: map[string]any{}}`, true},
		{"header mutation spelled as a concatenation", `package x
func f(ref map[string]any) { ref["header"+"Mutation"] = 1 }`, true},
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

// TestIndexStringConstants_ReadsEveryWayAConstantIsSpelled holds the index to
// each shape a string constant takes: a literal, a raw string, a concatenation,
// a conversion, a typed constant, a const block's repetition, a constant
// defined from another declared later or in another file, and one from an
// imported package. A constant that is not a string, or comes from outside the
// files, is left out.
func TestIndexStringConstants_ReadsEveryWayAConstantIsSpelled(t *testing.T) {
	sources := []packageFile{
		{"example.com/x", nil},
		{"example.com/x", nil},
		{"example.com/fields", nil},
	}
	srcs := []string{
		`package x
import "example.com/fields"
type key string
const (
	literal         = "headerMutation"
	raw             = ` + "`bodyMutation`" + `
	joined          = "header" + "Mutation"
	converted       = key("bodyMutation")
	typed       key = "headerMutation"
	first           = "bodyMutation"
	repeated
	fromLater       = later
	fromOtherFile   = elsewhere
	fromImport      = fields.Body
	counted         = len("x")
	number          = 7
	fromOutside     = strings.ToUpper
)
const later = "headerMutation"`,
		`package x
const elsewhere = "bodyMutation"`,
		`package fields
const Body = "bodyMutation"`,
	}
	for i, src := range srcs {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse source %d: %v", i, err)
		}
		sources[i].file = file
	}
	got := indexStringConstants(sources)
	want := map[string]string{
		"literal": "headerMutation", "raw": "bodyMutation", "joined": "headerMutation",
		"converted": "bodyMutation", "typed": "headerMutation", "first": "bodyMutation",
		"repeated": "bodyMutation", "fromLater": "headerMutation", "fromOtherFile": "bodyMutation",
		"fromImport": "bodyMutation", "later": "headerMutation", "elsewhere": "bodyMutation",
	}
	if !reflect.DeepEqual(got["example.com/x"], want) {
		t.Errorf("example.com/x constants:\n got %v\nwant %v", got["example.com/x"], want)
	}
	if got["example.com/fields"]["Body"] != "bodyMutation" {
		t.Errorf("example.com/fields constants: got %v", got["example.com/fields"])
	}
}

// TestInternalFilesWhere_PassesEachFilesPackagePath holds the walk to handing
// each file the import path of the package it is in, the path a bare constant
// in it resolves against.
func TestInternalFilesWhere_PassesEachFilesPackagePath(t *testing.T) {
	module := modulePath(t)
	seen := map[string]bool{}
	_, examined := internalFilesWhere(t, func(pkgPath string, file *ast.File) bool {
		seen[pkgPath] = true
		if base := pkgPath[strings.LastIndex(pkgPath, "/")+1:]; file.Name.Name != base && file.Name.Name != "main" {
			t.Errorf("a file of package %s was handed %s", file.Name.Name, pkgPath)
		}
		return false
	})
	if examined == 0 {
		t.Fatal("the walk examined no file")
	}
	if !seen[module+"/internal/controller"] {
		t.Errorf("no file was handed %s/internal/controller; saw %v", module, seen)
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
