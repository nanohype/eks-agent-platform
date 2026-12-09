/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestVClusterControlPlaneEgressUnderCilium: under the cilium engine the host
// kube-apiserver allowance is a CiliumNetworkPolicy, since the apiserver is a
// reserved entity there that no ipBlock matches. It selects the vcluster
// control-plane pod alone, and grants that pod the host apiserver and DNS and
// nothing else. Selecting more would hand every tenant workload the host API,
// which the tier exists to keep from them, and a wider rule would hand the
// syncer more than it needs.
func TestVClusterControlPlaneEgressUnderCilium(t *testing.T) {
	cl := ciliumTestClient(t)
	r := &PlatformReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}
	p := newPlatform(ctrlTestPlatform, "team")

	if err := r.ensureVClusterControlPlaneEgress(context.Background(), p); err != nil {
		t.Fatalf("ensureVClusterControlPlaneEgress: %v", err)
	}
	cnp := getCNP(t, cl, PlatformNamespace(p), "vcluster-control-plane")

	sel, _, _ := unstructured.NestedStringMap(cnp.Object, "spec", "endpointSelector", "matchLabels")
	if !maps.Equal(sel, vclusterControlPlaneSelector()) {
		t.Errorf("endpointSelector = %v, want the control-plane pod alone, %v", sel, vclusterControlPlaneSelector())
	}
	egress, found, _ := unstructured.NestedSlice(cnp.Object, "spec", "egress")
	if !found || len(egress) == 0 {
		t.Fatal("policy declares no egress; this check would pass vacuously")
	}
	sawAPIServer := false
	dnsPorts := map[string]bool{}
	for i, raw := range egress {
		rule := asObject(t, raw, fmt.Sprintf("egress[%d]", i))
		if entities, ok, _ := unstructured.NestedStringSlice(rule, "toEntities"); ok {
			if !slices.Equal(entities, []string{"kube-apiserver"}) {
				t.Errorf("egress[%d] reaches entities %v, want the host kube-apiserver alone", i, entities)
			}
			sawAPIServer = true
			continue
		}
		endpoints, _, _ := unstructured.NestedSlice(rule, "toEndpoints")
		if len(endpoints) != 1 {
			t.Errorf("egress[%d] = %v, want the host apiserver or kube-dns", i, rule)
			continue
		}
		labels, _, _ := unstructured.NestedStringMap(asObject(t, endpoints[0], fmt.Sprintf("egress[%d].toEndpoints[0]", i)), "matchLabels")
		want := map[string]string{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns"}
		if !maps.Equal(labels, want) {
			t.Errorf("egress[%d] reaches %v, want kube-dns in kube-system", i, labels)
		}
		toPorts, _, _ := unstructured.NestedSlice(rule, "toPorts")
		for j, tp := range toPorts {
			ports, _, _ := unstructured.NestedSlice(asObject(t, tp, fmt.Sprintf("egress[%d].toPorts[%d]", i, j)), "ports")
			for k, port := range ports {
				pm := asObject(t, port, fmt.Sprintf("egress[%d].toPorts[%d].ports[%d]", i, j, k))
				number, _, _ := unstructured.NestedString(pm, "port")
				protocol, _, _ := unstructured.NestedString(pm, "protocol")
				dnsPorts[number+"/"+protocol] = true
			}
		}
	}
	if !sawAPIServer {
		t.Error("no rule reaches the host kube-apiserver; the syncer would crash-loop dialing it")
	}
	if !maps.Equal(dnsPorts, map[string]bool{"53/UDP": true, "53/TCP": true}) {
		t.Errorf("DNS ports = %v, want 53 over UDP and TCP", dnsPorts)
	}
	if got := cnp.GetLabels(); !maps.Equal(got, r.labelsForPlatform(p)) {
		t.Errorf("labels = %v, want the Platform's %v", got, r.labelsForPlatform(p))
	}
}

// TestVClusterControlPlaneEgressReportsARefusedWrite: a refused write of the
// Cilium policy fails the reconcile. Only a kind the API server does not serve
// is skipped, so the error that reaches the caller is the refusal itself.
func TestVClusterControlPlaneEgressReportsARefusedWrite(t *testing.T) {
	refused := errors.New("admission refused the write")
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(ciliumNetworkPolicyGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(ciliumNetworkPolicyGVK.GroupVersion().WithKind("CiliumNetworkPolicyList"), &unstructured.UnstructuredList{})
	cl := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return refused },
	}).Build()
	r := &PlatformReconciler{Client: cl, NetworkEngine: NetworkEngineCilium}

	if err := r.ensureVClusterControlPlaneEgress(context.Background(), newPlatform(ctrlTestPlatform, "team")); !errors.Is(err, refused) {
		t.Errorf("ensureVClusterControlPlaneEgress = %v, want the refusal", err)
	}
}

// asObject is v as an unstructured object, failing the test when it is not one.
func asObject(t *testing.T, v interface{}, what string) map[string]interface{} {
	t.Helper()
	m, ok := v.(map[string]interface{})
	if !ok {
		t.Fatalf("%s is %T, not an object: %v", what, v, v)
	}
	return m
}

// TestVClusterPoliciesOnTheKubernetesEngine: the standard twins scope their
// reach as the Cilium ones do. The control plane's egress selects that pod
// alone and reaches the host apiserver on 443 and 6443 and kube-dns on 53. The
// API access reaches the control-plane pod alone on its backend port, and the
// vcluster's own CoreDNS on its DNS ports. Selecting every pod would hand each
// tenant workload the host API, which the tier exists to keep from them.
func TestVClusterPoliciesOnTheKubernetesEngine(t *testing.T) {
	ctx := context.Background()
	p := newPlatform(ctrlTestPlatform, "team")
	cl := newPolicyClient(t)
	r := &PlatformReconciler{Client: cl, NetworkEngine: "kubernetes"}
	if err := r.ensureVClusterControlPlaneEgress(ctx, p); err != nil {
		t.Fatalf("ensureVClusterControlPlaneEgress: %v", err)
	}
	if err := r.ensureVClusterAPIAccess(ctx, p); err != nil {
		t.Fatalf("ensureVClusterAPIAccess: %v", err)
	}

	cp := fetchPolicy(t, cl, p, "vcluster-control-plane")
	if !maps.Equal(cp.Spec.PodSelector.MatchLabels, vclusterControlPlaneSelector()) || len(cp.Spec.PodSelector.MatchExpressions) != 0 {
		t.Errorf("vcluster-control-plane selects %+v, want the control-plane pod alone, %v", cp.Spec.PodSelector, vclusterControlPlaneSelector())
	}
	if len(cp.Spec.Egress) != 2 {
		t.Fatalf("vcluster-control-plane carries %d egress rules, want the host apiserver and kube-dns: %+v", len(cp.Spec.Egress), cp.Spec.Egress)
	}
	if got := policyPorts(cp.Spec.Egress[0].Ports); !slices.Equal(got, []string{"443/TCP", "6443/TCP"}) {
		t.Errorf("the host apiserver rule opens %v, want 443 and 6443 over TCP alone", got)
	}
	if got := policyPorts(cp.Spec.Egress[1].Ports); !slices.Equal(got, []string{"53/UDP", "53/TCP"}) {
		t.Errorf("the DNS rule opens %v, want 53 over UDP and TCP", got)
	}

	access := fetchPolicy(t, cl, p, "vcluster-api-access")
	if len(access.Spec.Egress) != 2 {
		t.Fatalf("vcluster-api-access carries %d egress rules, want the vcluster apiserver and its DNS: %+v", len(access.Spec.Egress), access.Spec.Egress)
	}
	toAPI, toDNS := access.Spec.Egress[0], access.Spec.Egress[1]
	if len(toAPI.To) != 1 || toAPI.To[0].PodSelector == nil || toAPI.To[0].NamespaceSelector != nil ||
		!maps.Equal(toAPI.To[0].PodSelector.MatchLabels, vclusterControlPlaneSelector()) {
		t.Errorf("the API rule reaches %+v, want the control-plane pod alone, %v", toAPI.To, vclusterControlPlaneSelector())
	}
	if got := policyPorts(toAPI.Ports); !slices.Equal(got, []string{fmt.Sprintf("%d/TCP", vclusterAPIBackendPort)}) {
		t.Errorf("the API rule opens %v, want the backend port %d over TCP alone", got, vclusterAPIBackendPort)
	}
	if len(toDNS.To) != 1 || toDNS.To[0].PodSelector == nil || toDNS.To[0].NamespaceSelector != nil ||
		!maps.Equal(toDNS.To[0].PodSelector.MatchLabels, map[string]string{"k8s-app": vclusterDNSLabel}) {
		t.Errorf("the DNS rule reaches %+v, want the vcluster's own CoreDNS", toDNS.To)
	}
	wantDNS := make([]string, 0, 2*len(vclusterDNSBackendPorts))
	for _, port := range vclusterDNSBackendPorts {
		wantDNS = append(wantDNS, fmt.Sprintf("%d/UDP", port), fmt.Sprintf("%d/TCP", port))
	}
	if got := policyPorts(toDNS.Ports); !slices.Equal(got, wantDNS) {
		t.Errorf("the DNS rule opens %v, want %v", got, wantDNS)
	}
}
