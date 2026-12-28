/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// ensureFleetNetworkPolicy installs a NetworkPolicy in the tenant namespace
// selecting fleet pods (label agents.nanohype.dev/fleet=<name>). Its egress
// allows the Pod Identity credential endpoint, kube-dns, the Platform's model
// gateway and the OTel collector, and it admits no ingress source. Policies are
// additive, so the namespace's tenant-ingress still admits same-namespace
// callers on the gateway's port and the metrics scrapers it names, and
// tenant-egress adds the Platform's declared datastores.
//
// It allows the same four destinations as the Platform's tenant-egress policy,
// which also opens the datastores; a shared helper here would obscure the
// per-fleet vs per-namespace semantic.
//
//nolint:dupl // intentionally similar to platform_network_policy.go's tenant-egress
func (r *AgentFleetReconciler) ensureFleetNetworkPolicy(ctx context.Context, fleet *agentsv1alpha1.AgentFleet, p *platformv1alpha1.Platform) error {
	// On cilium the fleet egress policy is a CiliumNetworkPolicy
	// (ensureFleetCiliumEgress); emit this portable NetworkPolicy only on
	// non-cilium clusters (see ensureNetworkPolicy for the rationale).
	if r.NetworkEngine == NetworkEngineCilium {
		return nil
	}
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "fleet-" + fleet.Name,
			Namespace: PlatformNamespace(p),
		},
	}
	tcp := corev1.ProtocolTCP
	udp := corev1.ProtocolUDP
	dnsPort := intstr.FromInt(53)
	otlpGRPC := intstr.FromInt(otlpGRPCPort)
	otlpHTTP := intstr.FromInt(otlpHTTPPort)
	gatewayPort := intstr.FromInt(8080)
	credsPort := intstr.FromInt(80)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = map[string]string{
			"app.kubernetes.io/managed-by": "eks-agent-platform",
			LabelPlatform:                  p.Name,
			LabelFleet:                     fleet.Name,
		}
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{LabelFleet: fleet.Name},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress, networkingv1.PolicyTypeIngress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					// EKS Pod Identity creds endpoint (169.254.170.23:80) — see
					// ensureFleetCiliumEgress for the cilium host-entity variant.
					To: []networkingv1.NetworkPolicyPeer{{
						IPBlock: &networkingv1.IPBlock{CIDR: "169.254.170.23/32"},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &credsPort}},
				},
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dnsPort}, {Protocol: &tcp, Port: &dnsPort}},
				},
				{
					// The Platform's gateway, in this same namespace. A peer with
					// no NamespaceSelector means "this namespace"; default-deny
					// egress covers same-namespace traffic, so without this rule
					// fleet pods cannot reach their own gateway.
					To: []networkingv1.NetworkPolicyPeer{{
						PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
							"app.kubernetes.io/name":       "envoy",
							"app.kubernetes.io/component":  "proxy",
							"app.kubernetes.io/managed-by": "envoy-gateway",
						}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &gatewayPort}},
				},
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": collectorNamespace}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &otlpGRPC}, {Protocol: &tcp, Port: &otlpHTTP}},
				},
			},
			// No rule, with Ingress among the types: this policy admits no source.
			Ingress: nil,
		}
		return nil
	})
	return err
}

// ensureFleetCiliumEgress emits the per-fleet egress CiliumNetworkPolicy on
// cilium clusters — the shared tenant allow-list (including the host-entity Pod
// Identity creds endpoint) plus deny-all ingress, matching the fleet k8s NP
// twin. No-op on the kubernetes engine.
func (r *AgentFleetReconciler) ensureFleetCiliumEgress(ctx context.Context, fleet *agentsv1alpha1.AgentFleet, p *platformv1alpha1.Platform) error {
	if r.NetworkEngine != NetworkEngineCilium {
		return nil
	}
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "eks-agent-platform",
		LabelPlatform:                  p.Name,
		LabelFleet:                     fleet.Name,
	}
	return ensureCiliumEgress(ctx, r.Client, PlatformNamespace(p), "fleet-"+fleet.Name, map[string]interface{}{LabelFleet: fleet.Name}, labels, true, datastoreEgressPorts(p), awsServiceFQDNs(p, r.Region))
}
