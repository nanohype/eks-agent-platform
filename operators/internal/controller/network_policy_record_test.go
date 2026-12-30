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
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/diff"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	commonv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/common/v1alpha1"
	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/test/awsfake"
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
// They are compared as the first pass creates them, and again as a later pass puts them
// back: every policy is changed between two passes, as a tenant that may update one can
// (ADR 0003). It is changed in each way policyEdits has, since a renderer that finds
// part of what it writes in place may take the policy as written.
func TestNetworkPoliciesMatchTheRecord(t *testing.T) {
	onEachEngineAndTier(t, func(t *testing.T, engine, isolation string) {
		run := newPolicyRun(t, engine, isolation)
		if err := run.pass(); err != nil {
			t.Fatal(err)
		}
		run.wantPhase(t, phaseReady)
		recorded := policiesOnRecord(t, engine, isolation)
		comparePolicies(t, writtenPolicies(t, run.host), recorded)
		if run.workloads != run.host {
			for name := range writtenPolicies(t, run.workloads) {
				t.Errorf("%s was written into the virtual cluster, where nothing enforces it", name)
			}
		}
		for name, edit := range policyEdits {
			t.Run(name, func(t *testing.T) {
				editPolicies(t, run.host, edit)
				if err := run.pass(); err != nil {
					t.Fatal(err)
				}
				comparePolicies(t, writtenPolicies(t, run.host), recorded)
			})
		}
	})
}

// TestEachPolicySelectsThePodsItIsFor: a policy holds only the pods its selector
// matches, and one that matches none is accepted and holds nothing. So every pod
// the operator builds is matched by the policies written for it and by those of the
// whole namespace, and by no other: not the gateway's, nor the one for the virtual
// cluster's control plane. The pool's policy matches its metrics bridge as well, and
// opens the same egress the bridge's own does.
//
// On the vcluster tier the fleet's and the session's pods are written to the
// virtual cluster, and the syncer copies each to the host with its labels, of
// which it rewrites `release` and its own alone.
func TestEachPolicySelectsThePodsItIsFor(t *testing.T) {
	fleet, worker, bridge, session := recordFleet+"-triage", "sandbox-"+recordPool, "sandbox-"+recordPool+"-metrics", agentSandboxResourceName(sessionToRun())
	built := []string{worker, bridge, session, fleet}
	onEachEngineAndTier(t, func(t *testing.T, engine, isolation string) {
		want := map[string][]string{
			"tenant-egress":        built,
			"tenant-ingress":       built,
			"fleet-" + recordFleet: {fleet},
			worker:                 {worker, bridge},
			bridge:                 {bridge},
			session:                {session},
		}
		if isolation == isolationVCluster {
			want["vcluster-api-access"] = built
		}
		run := restoredPolicies(t, engine, isolation)
		pods := builtPods(t, run)
		owners := slices.Sorted(maps.Keys(pods))
		if !slices.Equal(owners, built) {
			t.Fatalf("the operator built pods for %v, want %v", owners, built)
		}
		got := map[string][]string{}
		for name, policy := range writtenPolicies(t, run.host) {
			selector := policySelector(t, name, policy)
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

// TestEachPolicyRestrictsTheDirectionsItIsFor: a policy restricts egress or ingress only
// where it says so, and one that does not leaves the direction open however few rules it
// has. A NetworkPolicy says so in its policyTypes, and Cilium's in a list of rules that
// is not empty. So a fleet's Cilium policy denies all ingress with one rule that names no
// source, where an empty list would leave ingress open.
func TestEachPolicyRestrictsTheDirectionsItIsFor(t *testing.T) {
	session := agentSandboxResourceName(sessionToRun())
	want := map[string][]string{
		"NetworkPolicy/tenant-ingress":                     {"ingress"},
		"NetworkPolicy/tenant-egress":                      {"egress"},
		"NetworkPolicy/gateway-egress":                     {"egress"},
		"NetworkPolicy/fleet-" + recordFleet:               {"egress", "ingress"},
		"NetworkPolicy/sandbox-" + recordPool:              {"egress", "ingress"},
		"NetworkPolicy/sandbox-" + recordPool + "-metrics": {"egress", "ingress"},
		"NetworkPolicy/" + session:                         {"egress", "ingress"},
		"NetworkPolicy/vcluster-control-plane":             {"egress"},
		"NetworkPolicy/vcluster-api-access":                {"egress"},
		"CiliumNetworkPolicy/tenant-egress":                {"egress"},
		"CiliumNetworkPolicy/gateway-egress":               {"egress"},
		"CiliumNetworkPolicy/fleet-" + recordFleet:         {"egress", "ingress"},
		"CiliumNetworkPolicy/vcluster-control-plane":       {"egress"},
		"CiliumNetworkPolicy/vcluster-api-access":          {"egress"},
	}
	got := map[string][]string{}
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		for name, policy := range writtenPolicies(t, restoredPolicies(t, engine, isolationVCluster).host) {
			types, _, err := unstructured.NestedStringSlice(policy, "spec", "policyTypes")
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got[name] = nil
			for _, direction := range []string{"egress", "ingress"} {
				rules, _, err := unstructured.NestedSlice(policy, "spec", direction)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				restricts := slices.ContainsFunc(types, func(kind string) bool { return strings.EqualFold(kind, direction) })
				if strings.HasPrefix(name, ciliumNetworkPolicyGVK.Kind+"/") {
					restricts = len(rules) > 0
				}
				if restricts {
					got[name] = append(got[name], direction)
				}
			}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the policies restrict %v, want %v", got, want)
	}
}

// TestNothingRunsBeforeThePoliciesThatHoldIt: a pod that starts first runs
// unrestricted until its policies are written. So each policy is written before
// the first pod it selects, and the two that hold the whole namespace before the
// project the tenant's own Applications need to write a pod there. The metrics
// bridge's own policy is the exception: it adds KEDA's way in to the pool's, which
// holds the bridge already.
func TestNothingRunsBeforeThePoliciesThatHoldIt(t *testing.T) {
	onEachEngineAndTier(t, func(t *testing.T, engine, isolation string) {
		run := newPolicyRun(t, engine, isolation)
		if err := run.pass(); err != nil {
			t.Fatal(err)
		}
		before := func(policy, other string) {
			t.Helper()
			first, second := slices.Index(*run.written, policy), slices.Index(*run.written, other)
			if first < 0 || second < 0 || first > second {
				t.Errorf("%s is write %d and %s write %d, want the policy first", policy, first, other, second)
			}
		}
		pods := builtPods(t, run)
		for name, policy := range writtenPolicies(t, run.host) {
			if name == "NetworkPolicy/"+metricsBridgeName(run.pool) {
				continue
			}
			for owner, labels := range pods {
				if !selects(policySelector(t, name, policy), labels) {
					continue
				}
				kind := "Deployment/"
				if owner == agentSandboxResourceName(run.session) {
					kind = "Pod/"
				}
				before(name, kind+owner)
			}
		}
		egress := "NetworkPolicy/tenant-egress"
		if engine == NetworkEngineCilium {
			egress = "CiliumNetworkPolicy/tenant-egress"
		}
		before(egress, "AppProject/"+run.platform.Name)
		before("NetworkPolicy/tenant-ingress", "AppProject/"+run.platform.Name)
	})
}

// TestWhatComesAndGoesLeavesTheOtherPolicies: the policies in a tenant namespace add
// up, and each pod is held by several. So whatever starts or stops there, every policy
// written for the rest stays as the record holds it. A deleted Platform deletes none,
// since its namespace's deletion takes the pods and the policies together.
func TestWhatComesAndGoesLeavesTheOtherPolicies(t *testing.T) {
	ofFleet := []string{"fleet-" + recordFleet}
	ofBridge := []string{"sandbox-" + recordPool + "-metrics"}
	ofPool := append([]string{"sandbox-" + recordPool}, ofBridge...)
	ofSession := []string{agentSandboxResourceName(sessionToRun())}
	for _, change := range []struct {
		name   string
		change func(*testing.T, policyRun)
		// own is what is written for what starts or stops.
		own []string
	}{
		{"another fleet", func(t *testing.T, run policyRun) { run.start(t, run.fleet.DeepCopy(), run.fleets) }, []string{"fleet-other"}},
		{"another pool", func(t *testing.T, run policyRun) { run.start(t, run.pool.DeepCopy(), run.pools) }, []string{"sandbox-other", "sandbox-other-metrics"}},
		{"another session", func(t *testing.T, run policyRun) { run.start(t, run.session.DeepCopy(), run.sessions) }, []string{"session-other"}},
		{"another fleet, come and gone", func(t *testing.T, run policyRun) { run.startAndStop(t, run.fleet.DeepCopy(), run.fleets) }, []string{"fleet-other"}},
		{"another pool, come and gone", func(t *testing.T, run policyRun) { run.startAndStop(t, run.pool.DeepCopy(), run.pools) }, []string{"sandbox-other", "sandbox-other-metrics"}},
		{"another session, come and gone", func(t *testing.T, run policyRun) { run.startAndStop(t, run.session.DeepCopy(), run.sessions) }, []string{"session-other"}},
		{"a deleted fleet", func(t *testing.T, run policyRun) { run.remove(t, run.fleet) }, ofFleet},
		{"a deleted pool", func(t *testing.T, run policyRun) { run.remove(t, run.pool) }, ofPool},
		{"a deleted session", func(t *testing.T, run policyRun) { run.remove(t, run.session) }, ofSession},
		{"a suspended Platform", func(t *testing.T, run policyRun) { run.suspend(t) }, append(ofBridge, ofFleet...)},
		{"a deleted Platform", func(t *testing.T, run policyRun) { run.remove(t, run.platform) }, nil},
	} {
		t.Run(change.name, func(t *testing.T) {
			onEachEngineAndTier(t, func(t *testing.T, engine, isolation string) {
				run := restoredPolicies(t, engine, isolation)
				change.change(t, run)
				comparePolicies(t, without(writtenPolicies(t, run.host), change.own), without(policiesOnRecord(t, engine, isolation), change.own))
			})
		})
	}
}

// TestAHeldPlatformPutsItsPoliciesBack: what stops a Platform's fleets, pools and
// sessions, or its deploys, leaves the application's own pods running. So the Platform's
// own policies are written on every pass, whether the kill-switch has suspended it, an
// SLO holds it, an earlier pass reported it Failed, its virtual cluster is down, or AWS
// refuses the calls the rest of the pass makes.
func TestAHeldPlatformPutsItsPoliciesBack(t *testing.T) {
	refused := errors.New("refused by AWS")
	ofWorkloads := []string{"fleet-" + recordFleet, "sandbox-" + recordPool, "sandbox-" + recordPool + "-metrics", agentSandboxResourceName(sessionToRun())}
	for _, held := range []struct {
		name string
		hold func(*testing.T, policyRun)
		// err is what the Platform's pass returns.
		err error
	}{
		{"by the kill-switch", func(t *testing.T, run policyRun) { run.suspend(t) }, nil},
		{"by an SLO", func(t *testing.T, run policyRun) {
			slo := sloPolicyWithHold("availability", run.platform.Name, true)
			slo.Namespace = run.platform.Namespace
			if err := run.host.Create(context.Background(), slo); err != nil {
				t.Fatal(err)
			}
			if windows, err := run.platforms.sloHoldWindows(context.Background(), run.platform); err != nil || len(windows) == 0 {
				t.Fatalf("the Platform is held by %v (%v), want one deny window", windows, err)
			}
		}, nil},
		{"as Failed", func(t *testing.T, run policyRun) {
			run.setStatus(t, func(status *platformv1alpha1.PlatformStatus) { status.Phase = phaseFailed })
		}, nil},
		{"by its virtual cluster", func(t *testing.T, run policyRun) {
			if run.workloads == run.host {
				return
			}
			kubeconfig := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: vclusterKubeconfigSecretName(), Namespace: PlatformNamespace(run.platform)}}
			if err := run.host.Delete(context.Background(), kubeconfig); err != nil {
				t.Fatal(err)
			}
			if ready, err := run.platforms.reconcileVClusterTier(context.Background(), run.platform); ready || err != nil {
				t.Fatalf("the virtual cluster is ready: %v (%v), want it down", ready, err)
			}
		}, nil},
		{"by AWS", func(_ *testing.T, run policyRun) {
			roles := awsfake.NewIAM()
			roles.GetReturnsErr = refused
			run.platforms.IAM = roles
		}, refused},
	} {
		t.Run(held.name, func(t *testing.T) {
			onEachEngineAndTier(t, func(t *testing.T, engine, isolation string) {
				run := restoredPolicies(t, engine, isolation)
				held.hold(t, run)
				openPolicies(t, run.host)
				if err := run.pass(); !errors.Is(err, held.err) {
					t.Fatalf("the pass returned %v, want %v", err, held.err)
				}
				comparePolicies(t, without(writtenPolicies(t, run.host), ofWorkloads), without(policiesOnRecord(t, engine, isolation), ofWorkloads))
			})
		})
	}
}

// TestARefusedPolicyWriteFailsTheReconcile: a policy the API server refused is
// not in place, so the reconciler that writes it returns the refusal, whether it
// was putting the policy back or creating it. One that went on would report its
// pods as held to a policy that is not there. The refusals are the API server's
// own: the operator's role or an admission policy does not allow the write, the policy
// is not a valid one, another writer came first, or the server cannot take the write
// now. No answer in time is one too. The vcluster tier writes every policy the namespace
// tier does, so it stands for both.
func TestARefusedPolicyWriteFailsTheReconcile(t *testing.T) {
	policies := schema.GroupResource{Resource: "networkpolicies"}
	refusals := map[string]error{
		"bad request":          apierrors.NewBadRequest("the body does not parse"),
		"unauthorized":         apierrors.NewUnauthorized("the token has expired"),
		"forbidden":            apierrors.NewForbidden(policies, "any", errors.New("not allowed")),
		"invalid":              apierrors.NewInvalid(schema.GroupKind{Kind: "NetworkPolicy"}, "any", nil),
		"conflict":             apierrors.NewConflict(policies, "any", errors.New("changed meanwhile")),
		"already exists":       apierrors.NewAlreadyExists(policies, "any"),
		"not found":            apierrors.NewNotFound(policies, "any"),
		"method not supported": apierrors.NewMethodNotSupported(policies, "update"),
		"too many requests":    apierrors.NewTooManyRequests("later", 1),
		"server timeout":       apierrors.NewServerTimeout(policies, "update", 1),
		"timeout":              apierrors.NewTimeoutError("request did not complete within requested timeout", 1),
		"unavailable":          apierrors.NewServiceUnavailable("no leader"),
		"internal error":       apierrors.NewInternalError(errors.New("a webhook did not answer")),
		"no answer in time":    context.DeadlineExceeded,
	}
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		run := restoredPolicies(t, engine, isolationVCluster)
		for name, policy := range policiesOnRecord(t, engine, isolationVCluster) {
			for status, refusal := range refusals {
				t.Run(engine+"/"+name+"/"+status, func(t *testing.T) {
					run.host.refuse, run.host.refusal = "", nil
					if err := run.pass(); err != nil {
						t.Fatal(err)
					}
					openPolicies(t, run.host)
					run.host.refuse, run.host.refusal = name, refusal
					if err := run.pass(); !errors.Is(err, refusal) {
						t.Errorf("putting it back was refused and the reconcilers returned %v", err)
					}
					if err := run.host.Delete(context.Background(), &unstructured.Unstructured{Object: policy}); err != nil {
						t.Fatal(err)
					}
					if err := run.pass(); !errors.Is(err, refusal) {
						t.Errorf("creating it was refused and the reconcilers returned %v", err)
					}
				})
			}
		}
	}
}

// TestARefusedPolicyWriteSaysWhichItWas: a pass writes many objects, and a sandbox pool
// alone takes two policies, so the error for a refused one says what was being written.
// The API server's answer need not, and here it does not. The Platform's tenant-ingress,
// tenant-egress and gateway-egress return the refusal as it came: the operator's log
// names the step that wrote them.
func TestARefusedPolicyWriteSaysWhichItWas(t *testing.T) {
	refusal := apierrors.NewTimeoutError("request did not complete within requested timeout", 1)
	says := map[string]string{
		"NetworkPolicy/fleet-workers":                "ensure NetworkPolicy",
		"NetworkPolicy/sandbox-batch":                "network policy",
		"NetworkPolicy/sandbox-batch-metrics":        "metrics bridge network policy",
		"NetworkPolicy/session-session":              "network policy",
		"NetworkPolicy/vcluster-api-access":          "ensure vcluster api access",
		"NetworkPolicy/vcluster-control-plane":       "ensure vcluster control-plane egress",
		"CiliumNetworkPolicy/fleet-workers":          "ensure CiliumNetworkPolicy",
		"CiliumNetworkPolicy/vcluster-api-access":    "ensure vcluster api access",
		"CiliumNetworkPolicy/vcluster-control-plane": "ensure vcluster control-plane egress",
	}
	namedByStep := []string{"tenant-ingress", "tenant-egress", "gateway-egress"}
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		for name := range without(policiesOnRecord(t, engine, isolationVCluster), namedByStep) {
			t.Run(engine+"/"+name, func(t *testing.T) {
				if says[name] == "" {
					t.Fatal("add to this test what the error for it says")
				}
				run := newPolicyRun(t, engine, isolationVCluster)
				run.host.refuse, run.host.refusal = name, refusal
				if err := run.pass(); !errors.Is(err, refusal) || !strings.Contains(err.Error(), ": "+says[name]) {
					t.Errorf("creating it was refused and the reconcilers returned %v, want the refusal and %q", err, ": "+says[name])
				}
			})
		}
	}
}

// TestTheOperatorsRoleAllowsEveryPolicyWrite: the reconcilers create a policy, put it
// back and delete it, and read it through a cache that lists and watches its kind. A
// role that allows less leaves a changed policy as it was made, with an error in the
// operator's log.
func TestTheOperatorsRoleAllowsEveryPolicyWrite(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.ClusterRole
	if err := yaml.UnmarshalStrict(body, &role); err != nil {
		t.Fatalf("parse the operator's role: %v", err)
	}
	for resource, group := range map[string]string{"networkpolicies": "networking.k8s.io", "ciliumnetworkpolicies": "cilium.io"} {
		for _, verb := range []string{"get", "list", "watch", "create", "update", "delete"} {
			if !slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
				return slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, resource) &&
					slices.Contains(rule.Verbs, verb) && len(rule.ResourceNames) == 0
			}) {
				t.Errorf("the operator's role does not let it %s %s.%s", verb, resource, group)
			}
		}
	}
}

// onEachEngineAndTier runs a test on each network engine and each isolation tier.
func onEachEngineAndTier(t *testing.T, test func(t *testing.T, engine, isolation string)) {
	t.Helper()
	for _, engine := range []string{kubernetesEngine, NetworkEngineCilium} {
		for _, isolation := range []string{"namespace", isolationVCluster} {
			t.Run(engine+"/"+isolation, func(t *testing.T) { test(t, engine, isolation) })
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
	// written names what the operator wrote in either, by kind and name, in the
	// order each was first written.
	written *[]string

	platform  *platformv1alpha1.Platform
	platforms *PlatformReconciler
	fleet     *agentsv1alpha1.AgentFleet
	fleets    *AgentFleetReconciler
	pool      *agentsv1alpha1.SandboxPool
	pools     *SandboxPoolReconciler
	session   *agentsv1alpha1.AgentSandbox
	sessions  *AgentSandboxReconciler
}

// pass runs each reconciler until it has written what it owns, and returns the errors
// they do.
func (run policyRun) pass() error {
	if err := settle(run.platform, run.platforms); err != nil {
		return err
	}
	return errors.Join(settle(run.fleet, run.fleets), settle(run.pool, run.pools), settle(run.session, run.sessions))
}

// start runs a second workload beside the record's, under the name "other".
func (run policyRun) start(t *testing.T, obj client.Object, r reconcile.Reconciler) {
	t.Helper()
	obj.SetName("other")
	obj.SetResourceVersion("")
	if err := run.host.Create(context.Background(), obj); err != nil {
		t.Fatalf("create a second %T: %v", obj, err)
	}
	if err := settle(obj, r); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(*run.written, func(name string) bool { return strings.HasSuffix(name, "-other") }) {
		t.Fatalf("nothing was written for a second %T", obj)
	}
}

// startAndStop runs a second workload beside the record's and deletes it again.
func (run policyRun) startAndStop(t *testing.T, obj client.Object, r reconcile.Reconciler) {
	t.Helper()
	run.start(t, obj, r)
	if err := run.host.Delete(context.Background(), obj); err != nil {
		t.Fatalf("delete the second %T: %v", obj, err)
	}
	if err := settle(obj, r); err != nil {
		t.Fatal(err)
	}
}

// remove deletes an object and has the reconcilers clean up after it.
func (run policyRun) remove(t *testing.T, obj client.Object) {
	t.Helper()
	if err := run.host.Delete(context.Background(), obj); err != nil {
		t.Fatalf("delete %T %s: %v", obj, obj.GetName(), err)
	}
	if err := run.pass(); err != nil {
		t.Fatal(err)
	}
}

// suspend fires the kill-switch, which the operator reads from a tag on the
// Platform's tenant role, and has the reconcilers follow it.
func (run policyRun) suspend(t *testing.T) {
	t.Helper()
	role := tenantRoleName(run.platforms.IAMCfg.ClusterName, run.platform)
	roles := awsfake.NewIAM()
	roles.SeedRole(role, "arn:aws:iam::123:role/"+role, iamtypes.Tag{Key: aws.String(suspendedTag), Value: aws.String("true")})
	run.platforms.IAM = roles
	if err := run.pass(); err != nil {
		t.Fatal(err)
	}
	run.wantPhase(t, phaseSuspended)
}

// setStatus changes the status an earlier pass left on the Platform.
func (run policyRun) setStatus(t *testing.T, change func(*platformv1alpha1.PlatformStatus)) {
	t.Helper()
	p := &platformv1alpha1.Platform{}
	if err := run.host.Get(context.Background(), client.ObjectKeyFromObject(run.platform), p); err != nil {
		t.Fatalf("read the Platform back: %v", err)
	}
	change(&p.Status)
	if err := run.host.Status().Update(context.Background(), p); err != nil {
		t.Fatalf("change the Platform's status: %v", err)
	}
}

func (run policyRun) wantPhase(t *testing.T, phase string) {
	t.Helper()
	p := &platformv1alpha1.Platform{}
	if err := run.host.Get(context.Background(), client.ObjectKeyFromObject(run.platform), p); err != nil {
		t.Fatalf("read the Platform back: %v", err)
	}
	if p.Status.Phase != phase {
		t.Fatalf("the Platform is %q after it reconciled, want %q", p.Status.Phase, phase)
	}
}

// policyCluster is a fake cluster that notes what is written in it, and the
// network policy kinds among that. A fake client stores an object of a kind its
// scheme does not hold, so a list of the kinds a test knows would miss one it does
// not.
type policyCluster struct {
	client.Client
	kinds map[schema.GroupVersionKind]bool
	// writes counts the writes of each policy, by kind and name.
	writes map[string]int
	// refuse names a policy, by kind and name, whose writes are answered with
	// refusal.
	refuse  string
	refusal error
}

// newPolicyCluster builds a cluster that adds what is written in it to written.
func newPolicyCluster(b *fake.ClientBuilder, written *[]string) *policyCluster {
	c := &policyCluster{kinds: map[schema.GroupVersionKind]bool{}, writes: map[string]int{}}
	admit := func(gvk schema.GroupVersionKind, name string) error {
		key := gvk.Kind + "/" + name
		if strings.HasSuffix(gvk.Kind, "NetworkPolicy") {
			if key == c.refuse {
				return c.refusal
			}
			c.kinds[gvk] = true
			c.writes[key]++
		}
		if !slices.Contains(*written, key) {
			*written = append(*written, key)
		}
		return nil
	}
	admitObject := func(obj client.Object) error {
		gvk, err := c.GroupVersionKindFor(obj)
		if err != nil {
			return err
		}
		return admit(gvk, obj.GetName())
	}
	c.Client = b.WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := admitObject(obj); err != nil {
				return err
			}
			return cl.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := admitObject(obj); err != nil {
				return err
			}
			return cl.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := admitObject(obj); err != nil {
				return err
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
		Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			applied, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
			if err != nil {
				return err
			}
			u := unstructured.Unstructured{Object: applied}
			if err := admit(u.GroupVersionKind(), u.GetName()); err != nil {
				return err
			}
			return cl.Apply(ctx, obj, opts...)
		},
	}).Build()
	return c
}

// newPolicyRun is a Platform that declares everything its policies are built
// from, with a fleet, an autoscaled sandbox pool and a session in it. Each of the
// three carries the labels the gateway's policy and the vcluster control plane's
// select by, which none of the pods built for it may have. On the vcluster tier its
// virtual cluster is up, with what the syncer and the chart write on the host already
// there.
func newPolicyRun(t *testing.T, engine, isolation string) policyRun {
	t.Helper()
	const region = "us-west-2"
	// The kinds the reconcilers use, and no more: a fake client reads its whole scheme
	// on every write.
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		appsv1.AddToScheme, corev1.AddToScheme, networkingv1.AddToScheme, rbacv1.AddToScheme,
		agentsv1alpha1.AddToScheme, governancev1alpha1.AddToScheme, platformv1alpha1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, gvk := range []schema.GroupVersionKind{appProjectGVK, argoApplicationGVK, ciliumNetworkPolicyGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}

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
	for _, workload := range []client.Object{fleet, pool, session} {
		workload.SetLabels(map[string]string{
			"app.kubernetes.io/name": "envoy", "app.kubernetes.io/component": "proxy", "app.kubernetes.io/managed-by": "envoy-gateway",
			"app": "vcluster", "release": "vcluster",
		})
	}

	var written []string
	host := newPolicyCluster(fake.NewClientBuilder().WithScheme(s).
		WithObjects(p, publishedGateway(p, "chat"), fleet, pool, session, syncedSAObject(p), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: vclusterKubeconfigSecretName(), Namespace: PlatformNamespace(p)},
			Data:       map[string][]byte{"config": []byte(targetTestKubeconfig)},
		}).
		WithStatusSubresource(p, fleet, pool, session), &written)
	workloads := host
	if isolation == isolationVCluster {
		workloads = newPolicyCluster(fake.NewClientBuilder().WithScheme(s), &written)
	}
	vcluster := &fakeVClusterFactoryUnit{vc: workloads}
	return policyRun{
		host: host, workloads: workloads, written: &written,
		platform: p, fleet: fleet, pool: pool, session: session,
		fleets:   &AgentFleetReconciler{Client: host, Scheme: s, NetworkEngine: engine, Region: region, VCluster: vcluster},
		pools:    &SandboxPoolReconciler{Client: host, Scheme: s, ShimImage: "ghcr.io/acme/operator:v1"},
		sessions: &AgentSandboxReconciler{Client: host, Scheme: s, VCluster: vcluster},
		platforms: &PlatformReconciler{
			Client: host, Scheme: s, NetworkEngine: engine, IAMCfg: IAMConfig{Region: region, Environment: "production"},
			VCluster: vcluster, VClusterCfg: testVClusterCfg,
			TenantMetricsScrapers: []MetricsScraper{
				{Namespace: "monitoring"},
				{
					Namespace: "otel-agent",
					PodLabels: map[string]string{"app.kubernetes.io/name": "otel-agent"},
					Ports:     []intstr.IntOrString{intstr.FromInt32(19001), intstr.FromString("metrics")},
				},
			},
		},
	}
}

// restoredPolicies is a run whose policies were opened once they were written,
// and then reconciled again.
func restoredPolicies(t *testing.T, engine, isolation string) policyRun {
	t.Helper()
	run := newPolicyRun(t, engine, isolation)
	if err := run.pass(); err != nil {
		t.Fatal(err)
	}
	run.wantPhase(t, phaseReady)
	openPolicies(t, run.host)
	if err := run.pass(); err != nil {
		t.Fatal(err)
	}
	return run
}

// policyEdits are the ways a policy in place is made to hold less than the one the
// operator writes: open to everything, or as the operator wrote it in all but one thing.
// Each takes a policy's spec, and whether it is Cilium's.
var policyEdits = map[string]func(spec map[string]any, cilium bool) map[string]any{
	// Cilium's can deny as well, which would add to what the operator writes.
	"open": func(_ map[string]any, cilium bool) map[string]any {
		if cilium {
			return map[string]any{
				"endpointSelector": map[string]any{},
				"egress":           []any{map[string]any{"toEntities": []any{"all"}}},
				"ingress":          []any{map[string]any{"fromEntities": []any{"all"}}},
				"egressDeny":       []any{map[string]any{"toEntities": []any{"world"}}},
			}
		}
		return map[string]any{
			"podSelector": map[string]any{},
			"policyTypes": []any{"Egress", "Ingress"},
			"egress":      []any{map[string]any{}},
			"ingress":     []any{map[string]any{}},
		}
	},
	// A selector with a label more matches no pod, and the policy holds none.
	"selecting no pod": func(spec map[string]any, cilium bool) map[string]any {
		return withSelector(spec, cilium, func(selector map[string]any) {
			labels, _ := selector["matchLabels"].(map[string]any)
			narrowed := map[string]any{"held": "no"}
			maps.Copy(narrowed, labels)
			selector["matchLabels"] = narrowed
		})
	},
	// Nor does one with an expression beside the labels the operator writes.
	"selecting no pod by an expression": func(spec map[string]any, cilium bool) map[string]any {
		return withSelector(spec, cilium, func(selector map[string]any) {
			selector["matchExpressions"] = []any{map[string]any{"key": "held", "operator": "Exists"}}
		})
	},
	// One direction at a time, whether or not the operator writes a rule for it.
	"with an egress rule more":  func(spec map[string]any, cilium bool) map[string]any { return withRuleMore(spec, "egress", cilium) },
	"with an ingress rule more": func(spec map[string]any, cilium bool) map[string]any { return withRuleMore(spec, "ingress", cilium) },
	"with a rule replaced": func(spec map[string]any, cilium bool) map[string]any {
		return withEachRuleList(spec, func(rules []any) []any {
			if len(rules) > 0 {
				rules[len(rules)-1] = anywhereOnPort22(cilium)
			}
			return rules
		})
	},
	// A policy denies a direction only where it says so, whatever rules it has.
	"denying less": func(spec map[string]any, cilium bool) map[string]any {
		if cilium {
			spec["enableDefaultDeny"] = map[string]any{"egress": false, "ingress": false}
			return spec
		}
		if types, _ := spec["policyTypes"].([]any); len(types) == 1 && types[0] == "Ingress" {
			spec["policyTypes"] = []any{"Egress"}
		} else {
			spec["policyTypes"] = []any{"Ingress"}
		}
		return spec
	},
}

func withSelector(spec map[string]any, cilium bool, change func(selector map[string]any)) map[string]any {
	field := "podSelector"
	if cilium {
		field = "endpointSelector"
	}
	selector, ok := spec[field].(map[string]any)
	if !ok {
		selector = map[string]any{}
	}
	change(selector)
	spec[field] = selector
	return spec
}

func withRuleMore(spec map[string]any, direction string, cilium bool) map[string]any {
	rules, _ := spec[direction].([]any)
	spec[direction] = append(rules, anywhereOnPort22(cilium))
	return spec
}

func withEachRuleList(spec map[string]any, change func([]any) []any) map[string]any {
	for _, direction := range []string{"egress", "ingress"} {
		if rules, ok := spec[direction].([]any); ok {
			spec[direction] = change(rules)
		}
	}
	return spec
}

// anywhereOnPort22 is a rule with one port and no peer, the form a declared datastore's
// has.
func anywhereOnPort22(cilium bool) map[string]any {
	if cilium {
		return map[string]any{"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "22", "protocol": "TCP"}}}}}
	}
	return map[string]any{"ports": []any{map[string]any{"port": int64(22), "protocol": "TCP"}}}
}

// editedOwner is the controller an edit makes a policy's. The operator writes no owner on
// a policy and takes none away.
var editedOwner = metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "edited", UID: "edited", Controller: ptr.To(true)}

// editPolicies changes the spec of every network policy in a cluster, its labels and
// its owner.
func editPolicies(t *testing.T, c *policyCluster, edit func(spec map[string]any, cilium bool) map[string]any) {
	t.Helper()
	for _, list := range c.policies(t) {
		for i := range list.Items {
			u := &list.Items[i]
			u.SetLabels(map[string]string{"edited": "true"})
			u.SetOwnerReferences([]metav1.OwnerReference{editedOwner})
			spec, _ := u.Object["spec"].(map[string]any)
			u.Object["spec"] = edit(spec, u.GroupVersionKind() == ciliumNetworkPolicyGVK)
			if err := c.Update(context.Background(), u); err != nil {
				t.Fatalf("edit %s: %v", u.GetName(), err)
			}
		}
	}
}

// openPolicies rewrites every network policy in a cluster to allow everything.
func openPolicies(t *testing.T, c *policyCluster) {
	t.Helper()
	editPolicies(t, c, policyEdits["open"])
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

// settle reconciles an object, and once more where the first pass took its
// finalizer and asked to run again at once.
func settle(obj client.Object, r reconcile.Reconciler) error {
	for range 2 {
		res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
		if err != nil {
			return fmt.Errorf("reconcile %T %s: %w", obj, obj.GetName(), err)
		}
		if res.RequeueAfter == 0 || res.RequeueAfter > time.Second {
			break
		}
	}
	return nil
}

// writtenPolicies reads every network policy in a cluster as the record writes
// it, by kind and name: whole, but for the metadata the API server sets and the owner
// an edit gives it.
func writtenPolicies(t *testing.T, c *policyCluster) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, list := range c.policies(t) {
		for i := range list.Items {
			u := &list.Items[i]
			for _, field := range []string{"creationTimestamp", "generation", "managedFields", "resourceVersion", "uid"} {
				unstructured.RemoveNestedField(u.Object, "metadata", field)
			}
			if reflect.DeepEqual(u.GetOwnerReferences(), []metav1.OwnerReference{editedOwner}) {
				u.SetOwnerReferences(nil)
			}
			name := u.GetKind() + "/" + u.GetName()
			if _, twice := out[name]; twice {
				t.Errorf("%s is written in two namespaces", name)
			}
			out[name] = asWritten(t, u.Object)
		}
	}
	return out
}

// policiesOnRecord reads what the record holds for one engine and isolation tier,
// by kind and name.
func policiesOnRecord(t *testing.T, engine, isolation string) map[string]map[string]any {
	t.Helper()
	files := []string{"any-engine", engine + "-engine"}
	if isolation == isolationVCluster {
		files = append(files, engine+"-engine-vcluster")
	}
	out := map[string]map[string]any{}
	for _, file := range files {
		maps.Copy(out, recordedPolicies(t, file))
	}
	return out
}

// without is a set of policies less those of the names given, of either kind.
func without(policies map[string]map[string]any, names []string) map[string]map[string]any {
	out := maps.Clone(policies)
	maps.DeleteFunc(out, func(key string, _ map[string]any) bool {
		_, name, _ := strings.Cut(key, "/")
		return slices.Contains(names, name)
	})
	return out
}

// comparePolicies holds a cluster's policies to those on record.
func comparePolicies(t *testing.T, got, want map[string]map[string]any) {
	t.Helper()
	for _, difference := range policyDifferences(t, got, want, reflect.DeepEqual) {
		t.Error(difference)
	}
}

// policyDifferences says how a cluster's policies differ from those on record, where
// same decides whether one is the policy recorded.
func policyDifferences(t *testing.T, got, want map[string]map[string]any, same func(got, want any) bool) []string {
	t.Helper()
	var out []string
	for _, name := range slices.Sorted(maps.Keys(got)) {
		switch recorded, ok := want[name]; {
		case !ok:
			out = append(out, fmt.Sprintf("the cluster holds %s, which %s does not:\n%s", name, networkPolicyRecord, asYAML(t, got[name])))
		case !same(got[name], recorded):
			out = append(out, fmt.Sprintf("%s is not the policy %s holds (- recorded, + written):\n%s", name, networkPolicyRecord, diff.Diff(recorded, got[name])))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if _, ok := got[name]; !ok {
			out = append(out, fmt.Sprintf("%s holds %s, which the cluster does not", networkPolicyRecord, name))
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
		if err := yaml.UnmarshalStrict([]byte(doc), &policy); err != nil {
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
// Deployment or Pod they write. None is on its node's own network, or on the host
// outside the Platform's namespace, where no policy written for it holds it. The syncer
// brings one from any namespace of the virtual cluster into the Platform's.
func builtPods(t *testing.T, run policyRun) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	for _, c := range []*policyCluster{run.host, run.workloads} {
		add := func(name, namespace string, labels map[string]string, spec corev1.PodSpec) {
			out[name] = labels
			if spec.HostNetwork {
				t.Errorf("%s runs on its node's network, where no policy holds it", name)
			}
			if c == run.host && namespace != PlatformNamespace(run.platform) {
				t.Errorf("%s runs in %s, where no policy written for it is", name, namespace)
			}
		}
		var deployments appsv1.DeploymentList
		if err := c.List(context.Background(), &deployments); err != nil {
			t.Fatalf("list Deployments: %v", err)
		}
		for _, d := range deployments.Items {
			add(d.Name, d.Namespace, d.Spec.Template.Labels, d.Spec.Template.Spec)
		}
		var pods corev1.PodList
		if err := c.List(context.Background(), &pods); err != nil {
			t.Fatalf("list Pods: %v", err)
		}
		for _, pod := range pods.Items {
			add(pod.Name, pod.Namespace, pod.Labels, pod.Spec)
		}
	}
	return out
}
