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
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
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

// networkingAPIPaths are the import paths of the NetworkPolicy types: the API's
// own, and client-go's constructors of the same names, which build a policy for
// server-side apply.
var networkingAPIPaths = []string{
	"k8s.io/api/networking/v1",
	"k8s.io/client-go/applyconfigurations/networking/v1",
}

// networkPolicySpecTypes are the networking/v1 types a NetworkPolicy's spec is
// made of. NetworkPolicy itself is not among them, since a reconciler deletes a
// policy by building one that names it and admits nothing.
var networkPolicySpecTypes = map[string]bool{
	"NetworkPolicySpec":        true,
	"PolicyType":               true,
	"NetworkPolicyIngressRule": true,
	"NetworkPolicyEgressRule":  true,
	"NetworkPolicyPeer":        true,
	"NetworkPolicyPort":        true,
	"IPBlock":                  true,
}

// networkPolicySpecFields are the fields of those types that nothing else the
// operator writes has. A file can write one of them on a policy another file
// built, or read from the API server, without naming a type. A Go type of another
// policy kind, such as Cilium's, is seen where a file writes a field of the same
// name, and not by the fields it has of its own.
var networkPolicySpecFields = map[string]bool{
	"PolicyTypes":       true,
	"PodSelector":       true,
	"NamespaceSelector": true,
	"Ingress":           true,
	"Egress":            true,
	"IPBlock":           true,
}

// networkPolicyKeys are the keys a network policy's spec is written with in an
// unstructured object, which is how the operator builds every
// CiliumNetworkPolicy: a Cilium rule's own, its ingress and egress rules' peers
// and ports, and a NetworkPolicy's.
var networkPolicyKeys = map[string]bool{
	"endpointSelector": true, "enableDefaultDeny": true,
	"ingress": true, "ingressDeny": true, "egress": true, "egressDeny": true,
	"toEndpoints": true, "toEntities": true, "toFQDNs": true, "toCIDR": true, "toCIDRSet": true,
	"toServices": true, "toGroups": true, "toNodes": true, "toRequires": true, "toPorts": true,
	"fromEndpoints": true, "fromEntities": true, "fromCIDR": true, "fromCIDRSet": true,
	"fromGroups": true, "fromNodes": true, "fromRequires": true, "icmps": true,
	"podSelector": true, "namespaceSelector": true, "policyTypes": true, "ipBlock": true,
}

// networkPolicyDocument matches a string that writes one of those keys as JSON, as YAML
// in either of its styles, as the path of a JSON patch, or as the name a struct's tag
// gives a field.
var networkPolicyDocument = func() *regexp.Regexp {
	keys := make([]string, 0, len(networkPolicyKeys))
	for key := range networkPolicyKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	anyKey := "(?:" + strings.Join(keys, "|") + ")"
	return regexp.MustCompile(`"` + anyKey + `"\s*:|\n[ \t-]*` + anyKey + `:|[{,]\s*` + anyKey + `\s*:|/spec/` + anyKey + `\b|json:"` + anyKey + `[",]`)
}()

// minRenderers sits below the number of authorization renderers under
// internal/, so a walk that stops finding them fails instead of passing over
// files it never judged. It does not prove each shape is still recognised:
// TestRendersAuthorization_RecognisesEachShape does.
const minRenderers = 14

// rendersAuthorization reports whether a parsed file contains a shape that
// builds an authorization document: a composite literal of an rbac/v1 grant
// type or of a policy document type, the IAM policy-language version literal,
// or any shape writesNetworkPolicy finds.
func rendersAuthorization(file *ast.File, pkgPath string, consts stringConstants) bool {
	sc := newScope(file, pkgPath, consts)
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
		}
		return !found
	})
	return found || writesNetworkPolicy(file, sc)
}

// isAuthorizationType reports whether a composite literal's type is, or is a
// slice or map of, an RBAC grant type or a policy document type.
func isAuthorizationType(expr ast.Expr, sc scope) bool {
	switch t := expr.(type) {
	case *ast.ArrayType:
		return isAuthorizationType(t.Elt, sc)
	case *ast.MapType:
		return isAuthorizationType(t.Value, sc)
	case *ast.StarExpr:
		return isAuthorizationType(t.X, sc)
	case *ast.Ident:
		return policyDocumentTypes[t.Name] || sc.namesType(t, []string{rbacAPIPath}, rbacGrantTypes)
	case *ast.SelectorExpr:
		return sc.namesType(t, []string{rbacAPIPath}, rbacGrantTypes)
	}
	return false
}

// writesNetworkPolicy reports whether a parsed file writes any part of a network
// policy's spec, for either engine. Leaving a part out can admit as much traffic
// as adding one: an egress rule with no peer reaches every address, and a policy
// with no policy type for a direction does not restrict it. So it looks for the
// parts wherever a file can set or drop one:
//
//   - a networking/v1 type the spec is made of, named anywhere;
//   - the spec of a NetworkPolicy, set in a function that names the type or in
//     its literal;
//   - a field only those types have, in a literal of any type, assigned, or
//     handed on by its address;
//   - one of the spec's keys in an unstructured object: in a map literal, by
//     assignment, or in a call that sets or removes it;
//   - one of those keys in a JSON or YAML document, a JSON patch's path or a struct's
//     tag.
//
// Reading any of them, or building a NetworkPolicy to delete it, is not a write. Nor
// is a field or a key of the same name in something else, where the file itself shows
// what it is: another Kubernetes API type's, such as a pod affinity's
// NamespaceSelector, a load balancer's Ingress, or a chart value's ingress, which is
// no list.
func writesNetworkPolicy(file *ast.File, sc scope) bool {
	isKey := func(expr ast.Expr) bool {
		value, ok := sc.stringValue(expr)
		return ok && networkPolicyKeys[value]
	}
	setsKey := func(key, value ast.Expr) bool {
		name, _ := sc.stringValue(key)
		return isKey(key) && (name != "ingress" && name != "egress" || !isScalarOrMap(value))
	}
	isField := func(expr ast.Expr) bool {
		id, ok := expr.(*ast.Ident)
		return ok && networkPolicySpecFields[id.Name]
	}
	isPolicy := func(expr ast.Expr) bool {
		return sc.namesType(expr, networkingAPIPaths, map[string]bool{"NetworkPolicy": true})
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.Ident:
			found = sc.namesType(x, networkingAPIPaths, networkPolicySpecTypes)
		case *ast.SelectorExpr:
			found = sc.namesType(x, networkingAPIPaths, networkPolicySpecTypes)
		case *ast.BasicLit:
			if value, ok := sc.stringValue(x); ok {
				found = networkPolicyDocument.MatchString(value)
			}
		case *ast.CompositeLit:
			for _, elt := range x.Elts {
				kv, keyed := elt.(*ast.KeyValueExpr)
				if keyed && (setsKey(kv.Key, kv.Value) || isField(kv.Key) && !sc.isOtherKubernetesType(x.Type)) {
					found = true
				}
				if isPolicy(x.Type) && (!keyed || isIdent(kv.Key, "Spec")) {
					found = true
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if ix, ok := lhs.(*ast.IndexExpr); ok && (len(x.Rhs) != len(x.Lhs) && isKey(ix.Index) || len(x.Rhs) == len(x.Lhs) && setsKey(ix.Index, x.Rhs[i])) {
					found = true
				}
				found = found || selectsThrough(lhs, networkPolicySpecFields)
			}
		case *ast.UnaryExpr:
			found = x.Op == token.AND && selectsThrough(x.X, networkPolicySpecFields)
		case *ast.CallExpr:
			found = setsNestedField(x) && slices.ContainsFunc(x.Args, isKey)
		case *ast.FuncDecl:
			found = names(x, isPolicy) && assignsSpec(x)
		}
		return !found
	})
	return found
}

// isScalarOrMap reports whether an expression is written out as a string, a number, a
// boolean or a map, none of which is a policy's list of rules.
func isScalarOrMap(expr ast.Expr) bool {
	switch x := expr.(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		return x.Name == "true" || x.Name == "false"
	case *ast.CompositeLit:
		_, isMap := x.Type.(*ast.MapType)
		return isMap
	}
	return false
}

// selectsThrough reports whether an expression reaches what it names through one
// of fields: np.Spec.Egress, np.Spec.Egress[0].To, *peer.IPBlock. A load balancer's
// Ingress is where it is reached, not a rule.
func selectsThrough(expr ast.Expr, fields map[string]bool) bool {
	for {
		switch x := expr.(type) {
		case *ast.SelectorExpr:
			if of, ok := x.X.(*ast.SelectorExpr); ok && of.Sel.Name == "LoadBalancer" {
				return false
			}
			if fields[x.Sel.Name] {
				return true
			}
			expr = x.X
		case *ast.IndexExpr:
			expr = x.X
		case *ast.SliceExpr:
			expr = x.X
		case *ast.StarExpr:
			expr = x.X
		case *ast.ParenExpr:
			expr = x.X
		default:
			return false
		}
	}
}

// setsNestedField reports whether a call can set or drop a key of an
// unstructured object: apimachinery's SetNested and RemoveNested helpers, and
// the delete builtin.
func setsNestedField(call *ast.CallExpr) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name == "delete" || strings.HasPrefix(fn.Name, "SetNested") || strings.HasPrefix(fn.Name, "RemoveNested")
	case *ast.SelectorExpr:
		return strings.HasPrefix(fn.Sel.Name, "SetNested") || strings.HasPrefix(fn.Sel.Name, "RemoveNested")
	}
	return false
}

// names reports whether an expression match accepts appears anywhere in root.
func names(root ast.Node, match func(ast.Expr) bool) bool {
	found := false
	ast.Inspect(root, func(n ast.Node) bool {
		if expr, ok := n.(ast.Expr); ok && match(expr) {
			found = true
		}
		return !found
	})
	return found
}

// assignsSpec reports whether a function assigns an object's Spec, or anything
// under it.
func assignsSpec(fn *ast.FuncDecl) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		if assign, ok := n.(*ast.AssignStmt); ok {
			for _, lhs := range assign.Lhs {
				found = found || selectsThrough(lhs, map[string]bool{"Spec": true})
			}
		}
		return !found
	})
	return found
}

// isIdent reports whether an expression is the bare name.
func isIdent(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}

// authorizationRenderers returns the module-relative paths of the files under
// internal/ that render an authorization document, and how many files it judged. A file
// that only declares values is not among them: it has no statement for a floor to cover,
// and the gate refuses a floor on a file it has no coverage of.
func authorizationRenderers(t *testing.T) ([]string, int) {
	t.Helper()
	consts := moduleStringConstants(t)
	return internalFilesWhere(t, func(pkgPath string, file *ast.File) bool {
		return hasStatements(file) && rendersAuthorization(file, pkgPath, consts)
	})
}

// hasStatements reports whether a file has a function with anything in its body.
func hasStatements(file *ast.File) bool {
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if block, ok := n.(*ast.BlockStmt); ok && len(block.List) > 0 {
			found = true
		}
		return !found
	})
	return found
}

func TestHasStatements(t *testing.T) {
	for src, want := range map[string]bool{
		"package x\nvar allowed = []string{\"443\"}": false,
		"package x\nfunc f() {}":                     false,
		"package x\nfunc f() { g() }":                true,
		"package x\nvar f = func() { g() }":          true,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := hasStatements(file); got != want {
			t.Errorf("hasStatements(%q) = %v, want %v", src, got, want)
		}
	}
}

// internalFilesWhere is filesWhere over internal/.
func internalFilesWhere(t *testing.T, match func(pkgPath string, file *ast.File) bool) ([]string, int) {
	t.Helper()
	return filesWhere(t, "internal", match)
}

// filesWhere walks a directory of the module and returns the module-relative
// path of every non-test Go file match accepts, plus the number of files it
// parsed. match is given each file's package import path along with the file.
func filesWhere(t *testing.T, dir string, match func(pkgPath string, file *ast.File) bool) ([]string, int) {
	t.Helper()
	module := modulePath(t)
	fset := token.NewFileSet()
	var renderers []string
	examined := 0
	root := filepath.Join(moduleRoot, dir)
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
// IAM, KMS or S3 policy, of Kubernetes RBAC, or of a network policy for either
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
			t.Errorf("%s renders an authorization document and has no fileFloors entry; add it at 100, or narrow rendersAuthorization if it renders none", path)
			continue
		}
		if floor != 100 {
			t.Errorf("%s renders an authorization document and is floored at %.0f, not 100", path, floor)
		}
	}
	t.Logf("%d authorization renderers in %d files examined under internal/", len(renderers), examined)
}

// TestAuthorizationIsRenderedUnderInternal fails on an authorization renderer anywhere
// else in the module, the operator's command among it. The gate measures internal/
// alone, so no floor would hold one there. test/ holds what the tests run against, and
// no part of the operator.
func TestAuthorizationIsRenderedUnderInternal(t *testing.T) {
	consts, module := moduleStringConstants(t), modulePath(t)
	outside := 0
	renderers, _ := filesWhere(t, ".", func(pkgPath string, file *ast.File) bool {
		top, _, _ := strings.Cut(strings.TrimPrefix(pkgPath, module+"/"), "/")
		if top == "internal" || top == "test" {
			return false
		}
		outside++
		return rendersAuthorization(file, pkgPath, consts)
	})
	for _, path := range renderers {
		t.Errorf("%s renders an authorization document outside internal/, where no coverage is measured; move it there, or narrow rendersAuthorization if it renders none", path)
	}
	if outside == 0 {
		t.Fatal("parsed no Go files outside internal/; the walk found nothing to judge")
	}
}

// authorizationDocument matches what an IAM, KMS or S3 policy or a Kubernetes RBAC
// object has in it, in JSON or YAML.
var authorizationDocument = regexp.MustCompile(`2012-10-17|rbac\.authorization\.k8s\.io`)

// holdsAuthorizationDocument reports whether a file that is not Go holds an
// authorization document, a network policy among them.
func holdsAuthorizationDocument(body string) bool {
	return authorizationDocument.MatchString(body) || networkPolicyDocument.MatchString("\n"+body)
}

// TestNoEmbeddedFileHoldsAnAuthorizationDocument fails on one in a file the module's
// binaries embed, wherever it is kept. The gate measures Go statements, so no floor
// would hold it, and the detector reads Go alone.
func TestNoEmbeddedFileHoldsAnAuthorizationDocument(t *testing.T) {
	for body, want := range map[string]bool{
		"podSelector: {}\n": true,
		"kind: CiliumNetworkPolicy\nspec:\n  egress:\n    - {}\n": true,
		`{"spec": {"policyTypes": ["Egress"]}}`:                   true,
		"apiVersion: rbac.authorization.k8s.io/v1\n":              true,
		`{"Version": "2012-10-17"}`:                               true,
		"kind: Deployment\n":                                      false,
		"the gateway's egress: one port\n":                        false,
	} {
		if got := holdsAuthorizationDocument(body); got != want {
			t.Errorf("holdsAuthorizationDocument(%q) = %v, want %v", body, got, want)
		}
	}
	list := exec.Command("go", "list", "-f", `{{range .EmbedFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}`, "./...")
	list.Dir = moduleRoot
	out, err := list.Output()
	if err != nil {
		t.Fatalf("list the files the module embeds: %v", err)
	}
	embedded := strings.Fields(string(out))
	if len(embedded) == 0 {
		t.Fatal("found no embedded file, and agentctl embeds its model defaults")
	}
	for _, path := range embedded {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if holdsAuthorizationDocument(string(body)) {
			t.Errorf("%s holds an authorization document and is embedded, where no coverage is measured; render it in Go under internal/", path)
		}
	}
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
// every shape it claims to, and passes a file that only reads RBAC or a network
// policy, or builds a NetworkPolicy to delete it.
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

		{"network policy rules under an alias", `package x
import netv1 "k8s.io/api/networking/v1"
var _ = []netv1.NetworkPolicyIngressRule{{}}`, true},
		{"network policy peer under the default name", `package x
import "k8s.io/api/networking/v1"
var _ = v1.NetworkPolicyPeer{}`, true},
		{"network policy peer through a dot import", `package x
import . "k8s.io/api/networking/v1"
var _ = NetworkPolicyPeer{}`, true},
		{"network policy spec", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = networkingv1.NetworkPolicySpec{}`, true},
		{"network policy types", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}`, true},
		{"network policy port", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = networkingv1.NetworkPolicyPort{}`, true},
		{"an address block", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = &networkingv1.IPBlock{CIDR: "169.254.170.23/32"}`, true},
		{"network policy rule declared empty", `package x
import networkingv1 "k8s.io/api/networking/v1"
func f() networkingv1.NetworkPolicyEgressRule { var rule networkingv1.NetworkPolicyEgressRule; return rule }`, true},
		{"network policy spec from new", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = new(networkingv1.NetworkPolicySpec)`, true},
		{"network policy peers from make", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = make([]networkingv1.NetworkPolicyPeer, 1)`, true},
		{"network policy rule under a type of the package's own", `package x
import networkingv1 "k8s.io/api/networking/v1"
type rule = networkingv1.NetworkPolicyIngressRule`, true},
		{"network policy rule changed through a parameter", `package x
import networkingv1 "k8s.io/api/networking/v1"
func f(rule *networkingv1.NetworkPolicyIngressRule) { rule.From = nil }`, true},
		{"network policy egress set with no type named", `package x
func f() { np := fetch(); np.Spec.Egress = nil }`, true},
		{"network policy rule changed in place", `package x
func f() { np := fetch(); np.Spec.Ingress[0].From = nil }`, true},
		{"network policy peer selector dropped", `package x
func f() { peer := scraper(); peer.PodSelector = nil }`, true},
		{"network policy egress handed on by its address", `package x
func f() { np := fetch(); widen(&np.Spec.Egress) }`, true},
		{"network policy spec another file built", `package x
import networkingv1 "k8s.io/api/networking/v1"
func f() { np := &networkingv1.NetworkPolicy{}; np.Spec = built() }`, true},
		{"network policy spec another file built, in the literal", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = &networkingv1.NetworkPolicy{Spec: built()}`, true},
		{"network policy literal without field names", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = networkingv1.NetworkPolicy{kind(), meta(), built()}`, true},
		{"network policy spec as an apply configuration", `package x
import networkingv1ac "k8s.io/client-go/applyconfigurations/networking/v1"
var _ = networkingv1ac.NetworkPolicy("x", "y").WithSpec(networkingv1ac.NetworkPolicySpec())`, true},
		{"network policy rule in another package's type", `package x
import "example.com/cilium/api"
var _ = &api.Rule{Egress: rules()}`, true},
		{"network policy built to delete it", `package x
import networkingv1 "k8s.io/api/networking/v1"
var _ = &networkingv1.NetworkPolicy{ObjectMeta: named("x")}`, false},
		{"network policy deleted beside another kind's spec", `package x
import networkingv1 "k8s.io/api/networking/v1"
func f() { remove(&networkingv1.NetworkPolicy{ObjectMeta: named("x")}) }
func g() { deploy := fetch(); deploy.Spec = built() }`, false},
		{"a pod affinity's namespaces", `package x
import corev1 "k8s.io/api/core/v1"
var _ = corev1.PodAffinityTerm{NamespaceSelector: everywhere()}`, false},
		{"a load balancer's address handed on", `package x
func f() { svc := fetch(); address(&svc.Status.LoadBalancer.Ingress[0]) }`, false},
		{"network policy only read", `package x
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
		{"cilium rule for a policy another file selects endpoints for", `package x
func f() any { return map[string]any{"toEntities": []any{"world"}} }`, true},
		{"cilium egress set by a nested-field helper", `package x
import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
func f(obj map[string]any) { _ = unstructured.SetNestedSlice(obj, rules(), "spec", "egress") }`, true},
		{"cilium ingress removed by a nested-field helper", `package x
import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
func f(obj map[string]any) { unstructured.RemoveNestedField(obj, "spec", "ingress") }`, true},
		{"cilium egress deleted from a map", `package x
func f(spec map[string]any) { delete(spec, "egress") }`, true},
		{"network policy as an unstructured object", `package x
var _ = map[string]any{"podSelector": map[string]any{}}`, true},
		{"a chart value named ingress", `package x
var _ = map[string]any{"ingress": map[string]any{"enabled": false}, "egress": 0.09}`, false},
		{"a chart value named ingress, assigned", `package x
func f(values map[string]any) { values["ingress"] = false }`, false},
		{"cilium endpoint selector only read", `package x
func f(spec map[string]any) any { return spec["endpointSelector"] }`, false},
		{"cilium egress only read, by a nested-field helper", `package x
import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
func f(obj map[string]any) { _, _, _ = unstructured.NestedSlice(obj, "spec", "egress") }`, false},

		{"network policy rule in a merge patch", "package x\nvar _ = []byte(`{\"spec\": {\"egress\": [{}]}}`)", true},
		{"network policy in a YAML document", "package x\nvar _ = `\nspec:\n  policyTypes: [Egress]\n`", true},
		{"network policy in a YAML document in one line", "package x\nvar _ = `{kind: Any, spec: {podSelector: {}, egress: [{}]}}`", true},
		{"cilium rule through a type of the package's own", "package x\ntype rule struct {\n\tTo []string `json:\"toEntities,omitempty\"`\n}", true},
		{"network policy rule removed by a JSON patch", "package x\nvar _ = `[{\"op\":\"remove\",\"path\":\"/spec/ingress/0\"}]`", true},
		{"a message about egress", `package x
func f(err error) error { return errorf("gateway egress: %w", err) }`, false},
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

// namesType reports whether an expression names one of the types of a package at
// one of paths: qualified by the name the file imports it under, or bare through
// a dot import.
func (sc scope) namesType(expr ast.Expr, paths []string, types map[string]bool) bool {
	switch x := expr.(type) {
	case *ast.Ident:
		return types[x.Name] && slices.ContainsFunc(sc.dotted, func(path string) bool { return slices.Contains(paths, path) })
	case *ast.SelectorExpr:
		pkg, ok := x.X.(*ast.Ident)
		return ok && types[x.Sel.Name] && slices.Contains(paths, sc.imported[pkg.Name])
	}
	return false
}

// isOtherKubernetesType reports whether an expression names a type of a Kubernetes API
// group other than networking's.
func (sc scope) isOtherKubernetesType(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && strings.HasPrefix(sc.imported[pkg.Name], "k8s.io/api/") && !slices.Contains(networkingAPIPaths, sc.imported[pkg.Name])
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
