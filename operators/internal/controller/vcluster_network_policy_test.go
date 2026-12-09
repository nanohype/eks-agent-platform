/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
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
		rule, _ := raw.(map[string]interface{})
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
		labels, _, _ := unstructured.NestedStringMap(endpoints[0].(map[string]interface{}), "matchLabels")
		want := map[string]string{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns"}
		if !maps.Equal(labels, want) {
			t.Errorf("egress[%d] reaches %v, want kube-dns in kube-system", i, labels)
		}
		toPorts, _, _ := unstructured.NestedSlice(rule, "toPorts")
		for _, tp := range toPorts {
			ports, _, _ := unstructured.NestedSlice(tp.(map[string]interface{}), "ports")
			for _, port := range ports {
				pm := port.(map[string]interface{})
				dnsPorts[pm["port"].(string)+"/"+pm["protocol"].(string)] = true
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
