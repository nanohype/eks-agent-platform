/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// The network policies are the tenant boundary, and a wrong one reports
// nothing. One that opens too much admits the traffic, and one that opens too
// little drops it with no error a pod can read. Coverage says a renderer's
// lines ran, not what they wrote.
//
// So testdata/network-policies holds every network policy the operator writes,
// in full, and these tests hold the reconcilers to it. A renderer that changes
// what a policy says changes a file there, where a reviewer reads the policy
// itself.
const (
	networkPolicyRecord = "testdata/network-policies"

	kubernetesEngine = "kubernetes"

	recordFleet   = "workers"
	recordPool    = "batch"
	recordSession = "session"
)

// TestNetworkPoliciesMatchTheRecord: on each engine and each isolation tier, the
// reconcilers write the policies the record holds on the host cluster, and no
// other: not a second policy for the other engine, which would add its rules to
// the first's, nor one of another kind. The vcluster tier writes the namespace
// tier's policies and two of its own. None goes into the virtual cluster, where
// nothing enforces it.
//
// Every policy is opened between two passes, as a tenant that may update one can
// (ADR 0003), so what is compared is what the reconcilers put back.
func TestNetworkPoliciesMatchTheRecord(t *testing.T) {
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		for _, tier := range []struct {
			isolation string
			files     []string
		}{
			{"namespace", []string{"any-engine", engine + "-engine"}},
			{isolationVCluster, []string{"any-engine", engine + "-engine", engine + "-engine-vcluster"}},
		} {
			t.Run(engine+"/"+tier.isolation, func(t *testing.T) {
				run := restoredPolicies(t, engine, tier.isolation)
				want := map[string]map[string]any{}
				for _, file := range tier.files {
					maps.Copy(want, recordedPolicies(t, file))
				}
				got := writtenPolicies(t, run.host)
				for _, name := range slices.Sorted(maps.Keys(got)) {
					switch recorded, ok := want[name]; {
					case !ok:
						t.Errorf("the operator writes %s, which the record does not hold:\n%s", name, asYAML(t, got[name]))
					case !reflect.DeepEqual(got[name], recorded):
						t.Errorf("%s is not the policy the record holds.\n--- written ---\n%s--- recorded ---\n%s", name, asYAML(t, got[name]), asYAML(t, recorded))
					}
				}
				for _, name := range slices.Sorted(maps.Keys(want)) {
					if _, ok := got[name]; !ok {
						t.Errorf("the record holds %s, which the operator does not write", name)
					}
				}
				if run.workloads != run.host {
					for name := range writtenPolicies(t, run.workloads) {
						t.Errorf("%s was written into the virtual cluster, where nothing enforces it", name)
					}
				}
			})
		}
	}
}

// TestEachPolicySelectsThePodsItIsFor: a policy holds only the pods its selector
// matches, and one that matches none is accepted and holds nothing. So every pod
// the operator builds is matched by the policy written for it, and by no policy
// that opens more: not the gateway's, which reaches Bedrock, nor the vcluster
// control plane's, which reaches the host API server. The pool's policy matches
// its metrics bridge as well, and opens the same egress the bridge's own does.
//
// On the vcluster tier the fleet's and the session's pods are written to the
// virtual cluster, and the syncer copies each to the host with its labels, of
// which it rewrites `release` and its own alone.
func TestEachPolicySelectsThePodsItIsFor(t *testing.T) {
	fleet, worker, bridge, session := recordFleet+"-triage", "sandbox-"+recordPool, "sandbox-"+recordPool+"-metrics", agentSandboxResourceName(sessionToRun())
	built := []string{worker, bridge, session, fleet}
	want := map[string][]string{
		"fleet-" + recordFleet: {fleet},
		worker:                 {worker, bridge},
		bridge:                 {bridge},
		session:                {session},
	}
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		for _, isolation := range []string{"namespace", isolationVCluster} {
			t.Run(engine+"/"+isolation, func(t *testing.T) {
				run := restoredPolicies(t, engine, isolation)
				pods := builtPods(t, run)
				owners := slices.Sorted(maps.Keys(pods))
				if !slices.Equal(owners, built) {
					t.Fatalf("the operator built pods for %v, want %v", owners, built)
				}
				got := map[string][]string{}
				for name, policy := range writtenPolicies(t, run.host) {
					selector := policySelector(t, name, policy)
					if len(selector) == 0 {
						continue // every pod in the namespace
					}
					for _, owner := range owners {
						if selects(selector, pods[owner]) {
							_, short, _ := strings.Cut(name, "/")
							got[short] = append(got[short], owner)
						}
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("the policies select %v, want %v", got, want)
				}
			})
		}
	}
}

// TestARefusedPolicyWriteFailsTheReconcile: a policy the API server refused is
// not in place, so the reconciler that writes it returns the refusal, whether it
// was putting the policy back or creating it. One that went on would report its
// pods as held to a policy that is not there. The vcluster tier writes every
// policy the namespace tier does, so it stands for both.
func TestARefusedPolicyWriteFailsTheReconcile(t *testing.T) {
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		run := restoredPolicies(t, engine, isolationVCluster)
		for _, file := range []string{"any-engine", engine + "-engine", engine + "-engine-vcluster"} {
			for name, policy := range recordedPolicies(t, file) {
				t.Run(engine+"/"+name, func(t *testing.T) {
					openPolicies(t, run.host)
					run.host.refuse = name
					if err := run.pass(); !errors.Is(err, errPolicyRefused) {
						t.Errorf("putting it back was refused and the reconcilers returned %v", err)
					}
					if err := run.host.Delete(context.Background(), &unstructured.Unstructured{Object: policy}); err != nil {
						t.Fatal(err)
					}
					if err := run.pass(); !errors.Is(err, errPolicyRefused) {
						t.Errorf("creating it was refused and the reconcilers returned %v", err)
					}
				})
			}
		}
	}
}

// policyWriters names the policies each function that writes one writes, by kind
// and name, as the record holds them.
var policyWriters = map[string][]string{
	"ensureNetworkPolicy":              {"NetworkPolicy/tenant-egress"},
	"ensureTenantCiliumEgress":         {"CiliumNetworkPolicy/tenant-egress"},
	"ensureTenantIngressPolicy":        {"NetworkPolicy/tenant-ingress"},
	"ensureGatewayEgressPolicy":        {"NetworkPolicy/gateway-egress"},
	"ensureGatewayCiliumEgress":        {"CiliumNetworkPolicy/gateway-egress"},
	"ensureFleetNetworkPolicy":         {"NetworkPolicy/fleet-" + recordFleet},
	"ensureFleetCiliumEgress":          {"CiliumNetworkPolicy/fleet-" + recordFleet},
	"ensureCiliumEgress":               {"CiliumNetworkPolicy/tenant-egress", "CiliumNetworkPolicy/fleet-" + recordFleet},
	"ensureSandboxNetworkPolicy":       {"NetworkPolicy/sandbox-" + recordPool},
	"ensureMetricsBridgeNetworkPolicy": {"NetworkPolicy/sandbox-" + recordPool + "-metrics"},
	"ensureAgentSandboxNetworkPolicy":  {"NetworkPolicy/" + agentSandboxResourceName(sessionToRun())},
	"ensureVClusterControlPlaneEgress": {"NetworkPolicy/vcluster-control-plane", "CiliumNetworkPolicy/vcluster-control-plane"},
	"ensureVClusterAPIAccess":          {"NetworkPolicy/vcluster-api-access", "CiliumNetworkPolicy/vcluster-api-access"},
}

// TestEveryFunctionThatWritesAPolicyIsRecorded: the record holds what one run of
// the reconcilers writes, so a policy that run does not reach would be missing
// from it in silence. The package's own source decides which functions write a
// policy, and each has a row in policyWriters naming one the record holds.
func TestEveryFunctionThatWritesAPolicyIsRecorded(t *testing.T) {
	recorded := map[string]bool{}
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		for _, file := range []string{"any-engine", engine + "-engine", engine + "-engine-vcluster"} {
			for name := range recordedPolicies(t, file) {
				recorded[name] = true
			}
		}
	}
	writers := functionsWritingAPolicy(t)
	named := map[string]bool{}
	for _, fn := range writers {
		if len(policyWriters[fn]) == 0 {
			t.Errorf("%s writes a network policy and policyWriters does not name which; record the policy it writes", fn)
		}
		for _, policy := range policyWriters[fn] {
			named[policy] = true
			if !recorded[policy] {
				t.Errorf("%s writes %s, which the record does not hold", fn, policy)
			}
		}
	}
	for fn := range policyWriters {
		if !slices.Contains(writers, fn) {
			t.Errorf("policyWriters names %s, which writes no network policy", fn)
		}
	}
	for policy := range recorded {
		if !named[policy] {
			t.Errorf("the record holds %s, and policyWriters names no function that writes it", policy)
		}
	}
}

// policyRun is one Platform, what runs in it, and the reconcilers that write its
// policies.
type policyRun struct {
	// host is the cluster the operator runs in, and workloads the one the
	// Platform's pods are written to, which on the vcluster tier is the virtual
	// cluster.
	host, workloads *policyCluster
	// pass runs each reconciler until it has written what it owns, and returns
	// the errors they do.
	pass func() error
}

// errPolicyRefused is how a policyCluster refuses a write.
var errPolicyRefused = errors.New("admission refused the write")

// policyCluster is a fake cluster that notes the network policy kinds created in
// it. A fake client stores an object of a kind its scheme does not hold, so a
// list of the kinds a test knows would miss one it does not.
type policyCluster struct {
	client.Client
	kinds map[schema.GroupVersionKind]bool
	// refuse names a policy, by kind and name, whose writes are refused.
	refuse string
}

func newPolicyCluster(b *fake.ClientBuilder) *policyCluster {
	c := &policyCluster{kinds: map[schema.GroupVersionKind]bool{}}
	admit := func(obj client.Object) error {
		gvk, err := c.GroupVersionKindFor(obj)
		switch {
		case err != nil:
			return err
		case !strings.HasSuffix(gvk.Kind, "NetworkPolicy"):
			return nil
		case gvk.Kind+"/"+obj.GetName() == c.refuse:
			return errPolicyRefused
		}
		c.kinds[gvk] = true
		return nil
	}
	c.Client = b.WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := admit(obj); err != nil {
				return err
			}
			return cl.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := admit(obj); err != nil {
				return err
			}
			return cl.Update(ctx, obj, opts...)
		},
	}).Build()
	return c
}

// vclusterInstalling is a virtual cluster that has not published its kubeconfig,
// which holds a Platform at Provisioning after it has written its policies.
type vclusterInstalling struct{}

func (vclusterInstalling) ClientFor(context.Context, *platformv1alpha1.Platform) (client.Client, error) {
	return nil, errVClusterNotReady
}
func (vclusterInstalling) Invalidate(*platformv1alpha1.Platform) {}

// newPolicyRun is a Platform that declares everything its policies are built
// from, with a fleet, an autoscaled sandbox pool and a session in it.
func newPolicyRun(t *testing.T, engine, isolation string) policyRun {
	t.Helper()
	const region = "us-west-2"
	s := vclusterProjectScheme(t)
	if err := agentsv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	s.AddKnownTypeWithName(ciliumNetworkPolicyGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(ciliumNetworkPolicyGVK.GroupVersion().WithKind("CiliumNetworkPolicyList"), &unstructured.UnstructuredList{})

	p := newPlatform(ctrlTestPlatform, "team")
	p.Namespace = ctrlTestNS
	p.Spec.Isolation = isolation
	for _, kind := range []platformv1alpha1.DatastoreKind{
		platformv1alpha1.DatastoreRelational, platformv1alpha1.DatastoreCache, platformv1alpha1.DatastoreStream,
		platformv1alpha1.DatastoreObjectStore, platformv1alpha1.DatastoreKeyValue, platformv1alpha1.DatastoreQueue,
	} {
		p.Spec.Datastores = append(p.Spec.Datastores, platformv1alpha1.DatastoreSpec{Name: strings.ToLower(string(kind)), Kind: kind})
	}
	p.Spec.Identity.Capabilities = []platformv1alpha1.Capability{platformv1alpha1.CapabilitySES, platformv1alpha1.CapabilityEventBridgeScheduler}
	p.Spec.Identity.DirectSecretReads = []string{"api-key"}

	platformRef := commonv1alpha1.LocalRef{Name: p.Name}
	fleet := agentFleet()
	fleet.Name = recordFleet
	pool, _ := sandboxPoolFixture()
	pool.Name = recordPool
	pool.Spec.PlatformRef = platformRef
	pool.Spec.APIKeySecret = &corev1.SecretKeySelector{Key: "key"}
	session := sessionToRun()
	session.Spec.PlatformRef = platformRef

	host := newPolicyCluster(fake.NewClientBuilder().WithScheme(s).
		WithObjects(p, publishedGateway(p, "chat"), fleet, pool, session).
		WithStatusSubresource(p, fleet, pool, session))
	run := policyRun{host: host, workloads: host}
	if isolation == isolationVCluster {
		run.workloads = newPolicyCluster(fake.NewClientBuilder().WithScheme(s))
	}
	ready := &fakeVClusterFactoryUnit{vc: run.workloads}
	platforms := &PlatformReconciler{
		Client: host, Scheme: s, NetworkEngine: engine, IAMCfg: IAMConfig{Region: region},
		VCluster: vclusterInstalling{}, VClusterCfg: testVClusterCfg,
		TenantMetricsScrapers: []MetricsScraper{
			{Namespace: "monitoring"},
			{
				Namespace: "otel-agent",
				PodLabels: map[string]string{"app.kubernetes.io/name": "otel-agent"},
				Ports:     []intstr.IntOrString{intstr.FromInt32(19001), intstr.FromString("metrics")},
			},
		},
	}
	run.pass = func() error {
		if err := settle(p, platforms); err != nil {
			return err
		}
		if err := host.Get(context.Background(), client.ObjectKeyFromObject(p), p); err != nil {
			t.Fatalf("read the Platform back: %v", err)
		}
		if isolation == isolationVCluster {
			p.Status.Phase = phaseReady
			if err := host.Status().Update(context.Background(), p); err != nil {
				t.Fatalf("mark the Platform's virtual cluster installed: %v", err)
			}
		}
		if p.Status.Phase != phaseReady {
			t.Fatalf("the Platform is %q after it reconciled, so nothing in it would reconcile", p.Status.Phase)
		}
		return errors.Join(
			settle(fleet, &AgentFleetReconciler{Client: host, Scheme: s, NetworkEngine: engine, Region: region, VCluster: ready}),
			settle(pool, &SandboxPoolReconciler{Client: host, Scheme: s, ShimImage: "ghcr.io/acme/operator:v1"}),
			settle(session, &AgentSandboxReconciler{Client: host, Scheme: s, VCluster: ready}),
		)
	}
	return run
}

// restoredPolicies is a run whose policies were opened once they were written,
// and then reconciled again.
func restoredPolicies(t *testing.T, engine, isolation string) policyRun {
	t.Helper()
	run := newPolicyRun(t, engine, isolation)
	if err := run.pass(); err != nil {
		t.Fatal(err)
	}
	openPolicies(t, run.host)
	if err := run.pass(); err != nil {
		t.Fatal(err)
	}
	return run
}

// openPolicies rewrites every network policy in a cluster to allow everything
// its kind can, and to deny something, for a kind that can.
func openPolicies(t *testing.T, c *policyCluster) {
	t.Helper()
	for _, list := range c.policies(t) {
		for i := range list.Items {
			u := &list.Items[i]
			u.SetLabels(map[string]string{"edited": "true"})
			u.Object["spec"] = map[string]any{
				"podSelector": map[string]any{},
				"policyTypes": []any{"Egress", "Ingress"},
				"egress":      []any{map[string]any{}},
				"ingress":     []any{map[string]any{}},
			}
			if u.GroupVersionKind() == ciliumNetworkPolicyGVK {
				u.Object["spec"] = map[string]any{
					"endpointSelector": map[string]any{},
					"egress":           []any{map[string]any{"toEntities": []any{"all"}}},
					"ingress":          []any{map[string]any{"fromEntities": []any{"all"}}},
					"egressDeny":       []any{map[string]any{"toEntities": []any{"world"}}},
				}
			}
			if err := c.Update(context.Background(), u); err != nil {
				t.Fatalf("open %s: %v", u.GetName(), err)
			}
		}
	}
}

// policies lists what a cluster holds of every network policy kind created in
// it.
func (c *policyCluster) policies(t *testing.T) []*unstructured.UnstructuredList {
	t.Helper()
	out := make([]*unstructured.UnstructuredList, 0, len(c.kinds))
	for gvk := range c.kinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := c.List(context.Background(), list); err != nil {
			t.Fatalf("list %s: %v", list.GetKind(), err)
		}
		if len(list.Items) == 0 {
			t.Fatalf("a %s was created and none is listed", gvk.Kind)
		}
		out = append(out, list)
	}
	return out
}

// sessionToRun is a session of the record's Platform.
func sessionToRun() *agentsv1alpha1.AgentSandbox {
	return &agentsv1alpha1.AgentSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: recordSession, Namespace: ctrlTestNS},
		Spec:       agentsv1alpha1.AgentSandboxSpec{Image: "ghcr.io/acme/agent:v1"},
	}
}

// settle reconciles an object twice: once to take its finalizer, and once to
// write what it owns.
func settle(obj client.Object, r reconcile.Reconciler) error {
	for range 2 {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}); err != nil {
			return fmt.Errorf("reconcile %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// writtenPolicies reads every network policy in a cluster as the record writes
// it, by kind and name.
func writtenPolicies(t *testing.T, c *policyCluster) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, list := range c.policies(t) {
		for i := range list.Items {
			u := &list.Items[i]
			out[u.GetKind()+"/"+u.GetName()] = asWritten(t, map[string]any{
				"apiVersion": u.GetAPIVersion(),
				"kind":       u.GetKind(),
				"metadata":   map[string]any{"name": u.GetName(), "namespace": u.GetNamespace(), "labels": u.GetLabels()},
				"spec":       u.Object["spec"],
			})
		}
	}
	return out
}

// recordedPolicies reads one file of the record, by kind and name.
func recordedPolicies(t *testing.T, name string) map[string]map[string]any {
	t.Helper()
	path := filepath.Join(networkPolicyRecord, name+".yaml")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the record: %v", err)
	}
	out := map[string]map[string]any{}
	for _, doc := range strings.Split(string(body), "\n---\n") {
		var policy map[string]any
		if err := yaml.Unmarshal([]byte(doc), &policy); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		u := unstructured.Unstructured{Object: policy}
		key := u.GetKind() + "/" + u.GetName()
		if _, twice := out[key]; twice || u.GetName() == "" {
			t.Fatalf("%s holds %q twice, or with no name", path, key)
		}
		out[key] = asWritten(t, policy)
	}
	return out
}

// asWritten is an object as JSON carries it, so one read from YAML and one read
// from a client compare equal when they say the same.
func asWritten(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func asYAML(t *testing.T, v any) string {
	t.Helper()
	out, err := yaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// policySelector is the labels a policy selects pods by, without the source
// prefix Cilium takes on a key. It is empty for a policy that selects every pod.
func policySelector(t *testing.T, name string, policy map[string]any) map[string]string {
	t.Helper()
	field := "podSelector"
	if strings.HasPrefix(name, ciliumNetworkPolicyGVK.Kind+"/") {
		field = "endpointSelector"
	}
	selector, found, err := unstructured.NestedMap(policy, "spec", field)
	if err != nil || !found {
		t.Fatalf("%s has no %s: %v", name, field, err)
	}
	for key := range selector {
		if key != "matchLabels" {
			t.Fatalf("%s selects pods by %s, which this test does not evaluate", name, key)
		}
	}
	labels, _, err := unstructured.NestedStringMap(selector, "matchLabels")
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	out := map[string]string{}
	for key, value := range labels {
		out[strings.TrimPrefix(key, "k8s:")] = value
	}
	return out
}

func selects(selector, labels map[string]string) bool {
	for key, value := range selector {
		if labels[key] != value {
			return false
		}
	}
	return true
}

// builtPods is the labels of every pod the reconcilers build, by the name of the
// Deployment or Pod they write.
func builtPods(t *testing.T, run policyRun) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	for _, c := range []*policyCluster{run.host, run.workloads} {
		var deployments appsv1.DeploymentList
		if err := c.List(context.Background(), &deployments); err != nil {
			t.Fatalf("list Deployments: %v", err)
		}
		for _, d := range deployments.Items {
			out[d.Name] = d.Spec.Template.Labels
		}
		var pods corev1.PodList
		if err := c.List(context.Background(), &pods); err != nil {
			t.Fatalf("list Pods: %v", err)
		}
		for _, pod := range pods.Items {
			out[pod.Name] = pod.Labels
		}
	}
	return out
}

// functionsWritingAPolicy returns the package's functions that name a network
// policy, for either engine, and write an object, or that hand one to
// ensureCiliumEgress. A teardown names a policy to delete it and writes nothing.
func functionsWritingAPolicy(t *testing.T) []string {
	t.Helper()
	writes := map[string]bool{
		"CreateOrUpdate": true, "CreateOrPatch": true,
		"Create": true, "Update": true, "Patch": true, "Apply": true,
	}
	var out []string
	forEachPackageFile(t, func(f *ast.File) {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var namesPolicy, writesObject bool
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					namesPolicy = namesPolicy || x.Name == "NetworkPolicy" || x.Name == "ciliumNetworkPolicyGVK"
					if x.Name == "ensureCiliumEgress" {
						namesPolicy, writesObject = true, true
					}
				case *ast.CallExpr:
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && writes[sel.Sel.Name] {
						writesObject = true
					}
				}
				return true
			})
			if namesPolicy && writesObject {
				out = append(out, fn.Name.Name)
			}
		}
	})
	return out
}
