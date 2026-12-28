/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The record holds what the reconcilers write for one Platform, and
// TestNoOtherSettingChangesAPolicy for every other value of its settings. The tests here
// read the operator's source for what neither can show: a policy that run does not
// reach, a step passed over, and something a policy depends on that is no setting. Each
// finds the forms it names, and no other.

// policyDeclarations is every function, variable, constant and type of the module that
// names a network policy's kind, or has ensureCiliumEgress write one, with the policies
// on record it writes. One with none reads or deletes a policy, or names its kind for
// the rest. One outside this package is named with its package's directory.
var policyDeclarations = map[string][]string{
	"PlatformReconciler.ensureNetworkPolicy":                 {"NetworkPolicy/tenant-egress"},
	"PlatformReconciler.ensureTenantCiliumEgress":            {"CiliumNetworkPolicy/tenant-egress"},
	"PlatformReconciler.ensureTenantIngressPolicy":           {"NetworkPolicy/tenant-ingress"},
	"PlatformReconciler.ensureGatewayEgressPolicy":           {"NetworkPolicy/gateway-egress"},
	"PlatformReconciler.ensureGatewayCiliumEgress":           {"CiliumNetworkPolicy/gateway-egress"},
	"PlatformReconciler.ensureVClusterControlPlaneEgress":    {"NetworkPolicy/vcluster-control-plane", "CiliumNetworkPolicy/vcluster-control-plane"},
	"PlatformReconciler.ensureVClusterAPIAccess":             {"NetworkPolicy/vcluster-api-access", "CiliumNetworkPolicy/vcluster-api-access"},
	"AgentFleetReconciler.ensureFleetNetworkPolicy":          {"NetworkPolicy/fleet-" + recordFleet},
	"AgentFleetReconciler.ensureFleetCiliumEgress":           {"CiliumNetworkPolicy/fleet-" + recordFleet},
	"ensureCiliumEgress":                                     {"CiliumNetworkPolicy/tenant-egress", "CiliumNetworkPolicy/fleet-" + recordFleet},
	"SandboxPoolReconciler.ensureSandboxNetworkPolicy":       {"NetworkPolicy/sandbox-" + recordPool},
	"SandboxPoolReconciler.ensureMetricsBridgeNetworkPolicy": {"NetworkPolicy/sandbox-" + recordPool + "-metrics"},
	"AgentSandboxReconciler.ensureAgentSandboxNetworkPolicy": {"NetworkPolicy/" + agentSandboxResourceName(sessionToRun())},

	"AgentFleetReconciler.cleanupFleetResources":    nil,
	"AgentSandboxReconciler.cleanupAgentSandbox":    nil,
	"SandboxPoolReconciler.cleanupSandboxResources": nil,
	"SandboxPoolReconciler.teardownAutoscaling":     nil,
	"PlatformReconciler.SetupWithManager":           nil,
	"ciliumNetworkPolicyGVK":                        nil,
}

// TestEveryDeclarationOfAPolicyIsRecorded: the record holds what one run of the
// reconcilers writes, so a policy that run does not reach would be missing from it in
// silence. Whatever builds one names its kind. So everything in the module that does is
// in policyDeclarations, with a policy the record holds or as one that writes none.
func TestEveryDeclarationOfAPolicyIsRecorded(t *testing.T) {
	recorded := map[string]bool{}
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		for name := range policiesOnRecord(t, engine, isolationVCluster) {
			recorded[name] = true
		}
	}
	found := declarationsNamingAPolicy(t)
	named := map[string]bool{}
	for name, writes := range found {
		policies, known := policyDeclarations[name]
		switch {
		case !known:
			t.Errorf("%s names a network policy's kind and is not in policyDeclarations; record the policy it writes", name)
		case writes && len(policies) == 0:
			t.Errorf("%s names a network policy's kind and writes an object, and policyDeclarations has it writing no policy", name)
		}
		for _, policy := range policies {
			named[policy] = true
			if !recorded[policy] {
				t.Errorf("%s writes %s, which the record does not hold", name, policy)
			}
		}
	}
	for name := range policyDeclarations {
		if _, ok := found[name]; !ok {
			t.Errorf("policyDeclarations has %s, which names no network policy's kind", name)
		}
	}
	for policy := range recorded {
		if !named[policy] {
			t.Errorf("the record holds %s, and policyDeclarations has nothing that writes it", policy)
		}
	}
}

// policyInputs is what a network policy is built from: each field that the files with a
// writer in them read, of a reconciler or of the object a policy is for, each variable
// of this package they use, and each function they call that is declared in another file
// or another package, those of Kubernetes' types and client aside.
var policyInputs = []string{
	// Which pods it is for, and where they run.
	"Platform.Name", "PlatformNamespace", "PlatformReconciler.labelsForPlatform",
	"AgentFleet.Name",
	"SandboxPool.Name", "sandboxResourceName", "sandboxPodLabels", "metricsBridgeName", "metricsBridgeLabels",
	"AgentSandbox.Name", "agentSandboxResourceName", "agentSandboxLabels",
	// What the Platform declares.
	"Platform.Spec.Datastores", "Platform.Spec.Identity.DirectSecretReads", "hasCapability",
	// How the operator is set up.
	"PlatformReconciler.NetworkEngine", "AgentFleetReconciler.NetworkEngine",
	"PlatformReconciler.IAMCfg.Region", "AgentFleetReconciler.Region",
	"PlatformReconciler.TenantMetricsScrapers", "scraperRules",
	// What it is written with. Nothing of the policy in place is among it: the egress
	// rules read are the writer's own, to which it adds more.
	"Unstructured.SetGroupVersionKind", "Unstructured.SetName", "Unstructured.SetNamespace", "Unstructured.SetLabels",
	"NetworkPolicy.Spec.Egress", "ciliumNetworkPolicyGVK", "vclusterDNSBackendPorts",
	"PlatformReconciler.Client", "AgentFleetReconciler.Client", "SandboxPoolReconciler.Client", "AgentSandboxReconciler.Client",
	"isNoKindMatch", "fmt.Errorf", "strconv.Itoa", "strings.Contains",
}

// TestEveryInputOfAPolicyIsListed: a policy that depends on something no test varies can
// change with it in silence: the operator's environment, a clock, a status, another
// Platform, a region the operator was not given. So what the policies are built from is
// a list. An entry added to it needs a test of what the policies are for each value it
// can have, unless it is one of the settings TestNoOtherSettingChangesAPolicy varies.
func TestEveryInputOfAPolicyIsListed(t *testing.T) {
	var files []*ast.File
	declared, variables := map[string]bool{}, map[string]bool{}
	forEachPackageFile(t, func(f *ast.File) {
		var here []string
		writes := false
		for _, decl := range f.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				here = append(here, functionName(decl))
				writes = writes || len(policyDeclarations[functionName(decl)]) > 0
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					if value, ok := spec.(*ast.ValueSpec); ok && decl.Tok == token.VAR {
						for _, name := range value.Names {
							variables[name.Name] = true
						}
					}
				}
			}
		}
		if writes {
			files = append(files, f)
			for _, name := range here {
				declared[name] = true
			}
		}
	})
	got := map[string]bool{}
	for _, f := range files {
		for _, input := range inputsOf(f, variables) {
			if !declared[input] {
				got[input] = true
			}
		}
	}
	for _, input := range slices.Sorted(maps.Keys(got)) {
		if !slices.Contains(policyInputs, input) {
			t.Errorf("a network policy depends on %s, which policyInputs does not have; test what the policies are for each value it can have", input)
		}
	}
	for _, input := range policyInputs {
		if !got[input] {
			t.Errorf("policyInputs has %s, which no network policy depends on", input)
		}
	}
}

// inputsOf is what a file's functions read through their receiver and parameters, and
// through each object they declare, by the type it is read from, the package's variables
// they use, the functions they call, and each condition of theirs that reads a name. An
// object they declare is the policy they write. A client fills it with what is in place,
// so a policy that keeps some of that, or is left alone because of it, depends on it. A
// name is in every policy written for what it names, and no test tries every one, so a
// condition on one counts by itself.
func inputsOf(f *ast.File, variables map[string]bool) []string {
	isOurAPI := func(path string) bool { return strings.Contains(path, "/operators/api/") }
	isKubernetes := func(path string) bool {
		return slices.ContainsFunc([]string{"k8s.io/api/", "k8s.io/apimachinery/", "sigs.k8s.io/controller-runtime/"},
			func(of string) bool { return strings.HasPrefix(path, of) })
	}
	packages := map[string]string{}
	for _, imported := range f.Imports {
		path, _ := strconv.Unquote(imported.Path.Value)
		name := path[strings.LastIndex(path, "/")+1:]
		if imported.Name != nil {
			name = imported.Name.Name
		}
		packages[name] = path
	}
	var out []string
	conditions := func(on ...ast.Expr) {
		for _, expr := range on {
			if expr != nil && readsAName.MatchString(types.ExprString(expr)) {
				out = append(out, "the condition "+types.ExprString(expr))
			}
		}
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		typed := map[string]string{}
		params := fn.Type.Params.List
		if fn.Recv != nil {
			params = append(slices.Clone(params), fn.Recv.List...)
		}
		for _, param := range params {
			for _, name := range param.Names {
				typed[name.Name] = lastName(strings.TrimPrefix(types.ExprString(param.Type), "*"))
			}
		}
		// What an assignment or a call puts something in.
		written := map[ast.Expr]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, to := range x.Lhs {
					written[to] = true
					name, isName := to.(*ast.Ident)
					if !isName || len(x.Lhs) != len(x.Rhs) {
						continue
					}
					if made, ok := x.Rhs[i].(*ast.UnaryExpr); ok && made.Op == token.AND {
						if object, ok := made.X.(*ast.CompositeLit); ok {
							typed[name.Name] = lastName(types.ExprString(object.Type))
						}
					}
				}
			case *ast.CallExpr:
				switch types.ExprString(x.Fun) {
				case "unstructured.SetNestedField", "unstructured.RemoveNestedField":
					written[x.Args[0]] = true
				}
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt:
				conditions(x.Cond)
			case *ast.SwitchStmt:
				conditions(x.Tag)
			case *ast.CaseClause:
				conditions(x.List...)
			case *ast.Ident:
				if variables[x.Name] {
					out = append(out, x.Name)
				}
			case *ast.SelectorExpr:
				root, field, _ := strings.Cut(types.ExprString(x), ".")
				path := packages[root]
				switch {
				case written[x]:
					return false
				case typed[root] != "":
					out = append(out, typed[root]+"."+field)
				case path != "" && !isKubernetes(path) && !isOurAPI(path):
					out = append(out, root+"."+field)
				default:
					return true
				}
				return false
			case *ast.CallExpr:
				switch called := x.Fun.(type) {
				case *ast.Ident:
					if types.Universe.Lookup(called.Name) == nil {
						out = append(out, called.Name)
					}
				case *ast.SelectorExpr:
					if isOurAPI(packages[types.ExprString(called.X)]) {
						out = append(out, types.ExprString(called))
					}
				}
			}
			return true
		})
	}
	return out
}

var readsAName = regexp.MustCompile(`\.(Name|GetName\(\))`)

// TestWhatReadsALabelOrAnAnnotation: one that changed what the operator does would be in
// no CRD, so nothing that goes through a Platform's settings would find it, and a person
// who may label an object could turn a policy off by it. So what reads one is a list, and
// nothing on it reads those of a Platform or of what runs in it.
func TestWhatReadsALabelOrAnAnnotation(t *testing.T) {
	want := []string{
		// Whether the namespace has any label yet, before the operator's go on it.
		"PlatformReconciler.ensureNamespace", "PlatformReconciler.ensureVClusterInternalBootstrap",
		// Which ServiceAccount the one vcluster's syncer wrote on the host is a copy of.
		"PlatformReconciler.discoverSyncedHostSA",
		// Whose the AppProject in place is.
		"checkProjectOwner",
		// Which of a ServiceAccount's labels Envoy Gateway wrote.
		"releaseFromEnvoyGateway",
	}
	got := map[string]bool{}
	forEachPackageFile(t, func(f *ast.File) {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			// What an assignment writes, and the type of a literal.
			noRead := map[ast.Expr]bool{}
			ast.Inspect(fn, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					for _, to := range x.Lhs {
						if ix, ok := to.(*ast.IndexExpr); ok {
							to = ix.X
						}
						noRead[to] = true
					}
				case *ast.CompositeLit:
					noRead[x.Type] = true
				case *ast.SelectorExpr:
					switch x.Sel.Name {
					case "Labels", "GetLabels", "HasLabel", "Annotations", "GetAnnotations", "HasAnnotation":
						if !noRead[x] {
							got[functionName(fn)] = true
						}
					}
				}
				return true
			})
		}
	})
	slices.Sort(want)
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, want) {
		t.Errorf("a label or an annotation is read in %v, want %v alone", names, want)
	}
}

// TestNoReconcilerReadsTheEnvironment: a variable of the operator's process that changed
// what it writes would be in no CRD and in none of the settings its reconcilers are built
// with, so neither the record nor the list of what a policy depends on would show it.
func TestNoReconcilerReadsTheEnvironment(t *testing.T) {
	forEachPackageFile(t, func(f *ast.File) {
		for _, imported := range f.Imports {
			if path, _ := strconv.Unquote(imported.Path.Value); path == "os" || path == "syscall" {
				t.Errorf("a file of the reconcilers imports %s, which reads the environment", path)
			}
		}
	})
}

// TestEveryPlatformStepRuns: the loop over the Platform's steps writes the policies its
// whole namespace is held to. A step left out for some Platforms, by a team's name or a
// flag of the operator's, would leave them without a policy that the record's Platform
// has. So the steps are listed once and the list is changed nowhere, and the loop does
// nothing but call each. A pass that ends before the loop is not found here.
func TestEveryPlatformStepRuns(t *testing.T) {
	listed, loops := 0, 0
	forEachPackageFile(t, func(f *ast.File) {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, to := range x.Lhs {
					if ix, ok := to.(*ast.IndexExpr); ok {
						to = ix.X
					}
					if name, ok := to.(*ast.Ident); ok && name.Name == "steps" {
						listed++
					}
				}
			case *ast.RangeStmt:
				if over, ok := x.X.(*ast.Ident); !ok || over.Name != "steps" {
					return true
				}
				loops++
				if len(x.Body.List) != 1 {
					t.Errorf("the loop over the Platform's steps holds %d statements, want the step's call and what follows its error alone", len(x.Body.List))
				}
			}
			return true
		})
	})
	if listed != 1 {
		t.Errorf("the Platform's steps are written %d times, want once, as the list", listed)
	}
	if loops != 1 {
		t.Errorf("found %d loops over the Platform's steps, want 1", loops)
	}
}

// TestEveryPolicyWriterIsCalledPlainly: a policy can also be skipped for some teams, or a
// refusal of it let pass, where its writer is called. So each call stands in its caller's
// own body, under no condition, and any error it returns ends the caller. A writer that is
// one of the Platform's steps is listed as itself, with nothing around it. A caller that
// ends before the call is not found here.
func TestEveryPolicyWriterIsCalledPlainly(t *testing.T) {
	named, plain := map[string]int{}, map[string]int{}
	for name, policies := range policyDeclarations {
		if len(policies) > 0 {
			named[lastName(name)] = 0
		}
	}
	forEachPackageFile(t, func(f *ast.File) {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			for _, stmt := range fn.Body.List {
				for _, name := range calledPlainly(stmt) {
					plain[name]++
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if _, writes := named[id.Name]; writes {
						named[id.Name]++
					}
				}
				return true
			})
		}
	})
	for name, times := range named {
		if plain[name] == 0 || plain[name] != times {
			t.Errorf("%s is named in %d places and called plainly in %d, want in every one, and in one at least", name, times, plain[name])
		}
	}
}

// calledPlainly names what one statement of a function's body calls whatever holds, with
// any error returned: `if err := r.x(…); err != nil { return … }`, `return x(…)`, and the
// list of the Platform's steps, each entry the name of a method and the method.
func calledPlainly(stmt ast.Stmt) []string {
	var names []string
	calls := func(from []ast.Expr) {
		for _, expr := range from {
			if call, ok := expr.(*ast.CallExpr); ok {
				names = append(names, lastName(types.ExprString(call.Fun)))
			}
		}
	}
	switch x := stmt.(type) {
	case *ast.IfStmt:
		init, ok := x.Init.(*ast.AssignStmt)
		if !ok || types.ExprString(x.Cond) != "err != nil" || x.Else != nil || len(x.Body.List) != 1 {
			return nil
		}
		if _, returns := x.Body.List[0].(*ast.ReturnStmt); returns {
			calls(init.Rhs)
		}
	case *ast.ReturnStmt:
		calls(x.Results)
	case *ast.AssignStmt:
		steps, ok := x.Rhs[0].(*ast.CompositeLit)
		if !ok || types.ExprString(x.Lhs[0]) != "steps" {
			return nil
		}
		for _, elt := range steps.Elts {
			step, ok := elt.(*ast.CompositeLit)
			if !ok || len(step.Elts) != 2 {
				continue
			}
			method, ok := step.Elts[1].(*ast.SelectorExpr)
			if ok && types.ExprString(step.Elts[0]) == strconv.Quote(method.Sel.Name) {
				names = append(names, method.Sel.Name)
			}
		}
	}
	return names
}

// lastName is a dotted name's last part.
func lastName(dotted string) string { return dotted[strings.LastIndex(dotted, ".")+1:] }

// functionName is a function's name, after its receiver's type where it is a method.
func functionName(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return fn.Name.Name
	}
	return strings.TrimPrefix(types.ExprString(fn.Recv.List[0].Type), "*") + "." + fn.Name.Name
}

// declarationsNamingAPolicy returns every declaration of the module, outside its tests,
// that names a network policy's kind, as a type or as a string, or calls
// ensureCiliumEgress, and whether it writes an object as well.
func declarationsNamingAPolicy(t *testing.T) map[string]bool {
	t.Helper()
	const root, own = "../..", "internal/controller"
	kind := regexp.MustCompile(`^"?([A-Z]\w*)?NetworkPolic(y|yList|ySpec|ies)"?$|^ciliumNetworkPolicyGVK$|^ensureCiliumEgress$`)
	writers := []string{"CreateOrUpdate", "CreateOrPatch", "Create", "Update", "Patch", "Apply", "ensureCiliumEgress"}
	out := map[string]bool{}
	judge := func(dir, name string, node ast.Node) {
		if dir != own {
			name = filepath.ToSlash(dir) + "." + name
		}
		var names, writes bool
		ast.Inspect(node, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				names = names || kind.MatchString(x.Name)
			case *ast.BasicLit:
				names = names || kind.MatchString(x.Value)
			case *ast.CallExpr:
				writes = writes || slices.Contains(writers, lastName(types.ExprString(x.Fun)))
			}
			return true
		})
		if names {
			out[name] = writes
		}
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		dir, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				judge(dir, functionName(decl), decl)
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					switch spec := spec.(type) {
					case *ast.ValueSpec:
						judge(dir, spec.Names[0].Name, spec)
					case *ast.TypeSpec:
						judge(dir, spec.Name.Name, spec)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the module: %v", err)
	}
	return out
}
