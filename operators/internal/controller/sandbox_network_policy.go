/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	agentsv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/agents/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// sandboxEgressRules are the NetworkPolicy egress rules shared by sandbox
// workloads: kube-dns for resolution, and outbound HTTPS to any address
// except the cloud instance-metadata endpoint. A plain NetworkPolicy
// cannot match an FQDN, so HTTPS is allowed broadly with that one
// exclusion.
func sandboxEgressRules() []networkingv1.NetworkPolicyEgressRule {
	tcp := corev1.ProtocolTCP
	udp := corev1.ProtocolUDP
	dnsPort := intstr.FromInt(53)
	httpsPort := intstr.FromInt(443)
	return []networkingv1.NetworkPolicyEgressRule{
		{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
			}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dnsPort}, {Protocol: &tcp, Port: &dnsPort}},
		},
		{
			To: []networkingv1.NetworkPolicyPeer{{
				IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: []string{metadataServiceCIDR}},
			}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &httpsPort}},
		},
	}
}

// ensureSandboxNetworkPolicy installs a NetworkPolicy selecting the pool's
// pods, its workers and the metrics bridge, which carries the pool's label
// too: it admits no ingress source, and narrows egress to kube-dns and
// outbound HTTPS (the worker's poll loop to api.anthropic.com). A plain
// NetworkPolicy cannot match an FQDN, so the HTTPS rule is any address
// except the cloud instance-metadata endpoint, which agent tool calls
// must never reach. Policies are additive, so the namespace's tenant-egress adds
// its destinations, the declared datastores among them, tenant-ingress its
// sources, and the bridge's own policy KEDA.
func (r *SandboxPoolReconciler) ensureSandboxNetworkPolicy(ctx context.Context, pool *agentsv1alpha1.SandboxPool, p *platformv1alpha1.Platform) error {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxResourceName(pool), Namespace: PlatformNamespace(p)},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = sandboxPodLabels(pool, p)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{LabelSandboxPool: pool.Name},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress, networkingv1.PolicyTypeIngress},
			Egress:      sandboxEgressRules(),
			// No rule, with Ingress among the types: this policy admits no source.
			Ingress: nil,
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("network policy: %w", err)
	}
	return nil
}

// ensureMetricsBridgeNetworkPolicy installs a NetworkPolicy selecting the
// metrics bridge pod. The tenant namespace is default-deny, so the bridge
// needs explicit rules: this policy admits ingress from the keda namespace
// alone (its scaler scrapes the bridge), and egress only to kube-dns and
// outbound HTTPS (the call to api.anthropic.com), the instance-metadata
// endpoint excluded. Policies are additive, so the namespace's tenant-egress adds
// its destinations and tenant-ingress its sources, among them same-namespace
// callers on the gateway's port, which is the bridge's too.
func (r *SandboxPoolReconciler) ensureMetricsBridgeNetworkPolicy(ctx context.Context, pool *agentsv1alpha1.SandboxPool, p *platformv1alpha1.Platform) error {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: metricsBridgeName(pool), Namespace: PlatformNamespace(p)},
	}
	tcp := corev1.ProtocolTCP
	shimPort := intstr.FromInt(metricsShimPort)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = metricsBridgeLabels(pool, p)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{LabelMetricsBridge: pool.Name},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress, networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "keda"}},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &shimPort}},
			}},
			Egress: sandboxEgressRules(),
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("metrics bridge network policy: %w", err)
	}
	return nil
}

// ensureAgentSandboxNetworkPolicy installs the default-deny NetworkPolicy
// for the session pod: it admits no ingress source, and allows egress only to
// kube-dns and outbound HTTPS, with the cloud instance-metadata endpoint
// excluded. Policies are additive, so the namespace's tenant-egress adds its
// destinations and tenant-ingress its sources.
//
// It deliberately does not open the EKS Pod Identity credential endpoint
// (169.254.170.23:80), which is where the session pod's AWS credentials come
// from. The Platform's own tenant-egress policy selects every pod in the
// namespace and allows it there — on cilium, as a CiliumNetworkPolicy against
// the reserved host entity, which is the only form that can match it. Network
// policies are additive, so the session pod gets that rule without this one
// restating it, and the credential path stays owned by one policy rather than
// two that can disagree.
func (r *AgentSandboxReconciler) ensureAgentSandboxNetworkPolicy(ctx context.Context, box *agentsv1alpha1.AgentSandbox, p *platformv1alpha1.Platform) error {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: agentSandboxResourceName(box), Namespace: PlatformNamespace(p)},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = agentSandboxLabels(box, p)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{LabelAgentSandbox: box.Name},
			},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress, networkingv1.PolicyTypeIngress},
			Egress:      sandboxEgressRules(),
			// No rule, with Ingress among the types: this policy admits no source.
			Ingress: nil,
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("network policy: %w", err)
	}
	return nil
}
