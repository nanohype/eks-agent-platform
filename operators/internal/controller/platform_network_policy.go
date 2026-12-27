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

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// ensureNetworkPolicy installs the tenant default-deny + selective-allow
// egress policy. The bedrock-egress Helm chart publishes a readable copy of it in
// a ConfigMap, without the datastore rule, and the operator does not read that.
//
// Each fleet's own NetworkPolicy allows its pods the same four destinations.
// The Platform's declared datastores are opened here alone, and they reach
// fleet pods too, since this policy selects every pod in the namespace and
// policies are additive. A shared helper would obscure the per-namespace vs
// per-fleet semantic.
//
//nolint:dupl // intentionally similar to agentfleet_network_policy.go's fleet policy
func (r *PlatformReconciler) ensureNetworkPolicy(ctx context.Context, p *platformv1alpha1.Platform) error {
	// On cilium the tenant egress policy is a CiliumNetworkPolicy
	// (ensureTenantCiliumEgress) — a vanilla NetworkPolicy can't allow egress to
	// the EKS Pod Identity creds endpoint (the reserved host entity). Emit this
	// portable NetworkPolicy only on non-cilium clusters.
	if r.NetworkEngine == NetworkEngineCilium {
		return nil
	}
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tenant-egress",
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
	// The tenant's own declared datastores. Built before the spec so the rule
	// can be appended below only when the Platform asked for one.
	var datastoreRule []networkingv1.NetworkPolicyEgressRule
	if ports := datastoreEgressPorts(p); len(ports) > 0 {
		npPorts := make([]networkingv1.NetworkPolicyPort, 0, len(ports))
		for _, prt := range ports {
			pp := intstr.FromInt(prt)
			npPorts = append(npPorts, networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: &pp})
		}
		// No `To`, which in a NetworkPolicy means any destination on these
		// ports. Aurora and ElastiCache get their addresses from the substrate
		// at provision time and the operator does not know them; the port is
		// the bound that holds without guessing a CIDR. Mirrors the cilium
		// twin's toEntities "all" so the two engines enforce the same thing.
		datastoreRule = append(datastoreRule, networkingv1.NetworkPolicyEgressRule{Ports: npPorts})
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = r.labelsForPlatform(p)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{}, // all pods in the tenant namespace
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					// EKS Pod Identity credential endpoint (169.254.170.23:80).
					// On cilium this is the reserved host entity and needs a
					// CiliumNetworkPolicy (ensureTenantCiliumEgress); on other
					// CNIs the link-local /32 ipBlock works here.
					To: []networkingv1.NetworkPolicyPeer{{
						IPBlock: &networkingv1.IPBlock{CIDR: "169.254.170.23/32"},
					}},
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &tcp, Port: &credsPort},
					},
				},
				{
					// DNS: kube-dns in kube-system on UDP/TCP 53.
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"},
						},
						PodSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"k8s-app": "kube-dns"},
						},
					}},
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &udp, Port: &dnsPort},
						{Protocol: &tcp, Port: &dnsPort},
					},
				},
				{
					// The Platform's model gateway, whose Envoy runs in this
					// same namespace. A peer with no NamespaceSelector means
					// "this namespace" — and default-deny egress applies to
					// same-namespace traffic too, so without this rule the
					// tenant cannot reach its own gateway at all.
					To: []networkingv1.NetworkPolicyPeer{{
						PodSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app.kubernetes.io/name":       "envoy",
								"app.kubernetes.io/component":  "proxy",
								"app.kubernetes.io/managed-by": "envoy-gateway",
							},
						},
					}},
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &tcp, Port: &gatewayPort},
					},
				},
				{
					// The OTel collector gateway. Namespace and ports come
					// from the constants otelExporterEndpoint renders the
					// stamped address from, so this rule opens the port that
					// address names.
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"kubernetes.io/metadata.name": collectorNamespace},
						},
					}},
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &tcp, Port: &otlpGRPC},
						{Protocol: &tcp, Port: &otlpHTTP},
					},
				},
			},
		}
		np.Spec.Egress = append(np.Spec.Egress, datastoreRule...)
		return nil
	})
	return err
}

// ensureTenantIngressPolicy closes the other direction of the tenant boundary.
//
// ensureNetworkPolicy selects every pod in the namespace but declares
// PolicyTypes: [Egress] only, and a policy that names no Ingress type does not
// restrict ingress at all — it is not a deny, it is an absence. This one selects
// every pod too, the tenant's own chart-deployed application pods among them.
// Nothing else the operator writes holds those at ingress, and without this
// policy any pod on the cluster could reach them.
//
// A separate policy rather than another field on the shared one, for the reason
// ensureGatewayEgressPolicy already states: policies are additive, and the
// tenant chart ships its own NetworkPolicy declaring whatever ingress its
// application actually serves. Adding rules here would put the operator in the
// business of guessing that.
//
// Two exceptions, and they are the two that break silently if omitted:
//
//   - Same-namespace callers on the gateway's port. The tenant egress rule lets
//     an application pod SEND to its own Envoy, but a deny-all ingress on the
//     Envoy refuses the delivery, and the failure surfaces as model calls timing
//     out against a Gateway that reports healthy. This policy selects every pod,
//     so the rule admits those callers on that port to every pod in the
//     namespace, the sandbox pool's metrics bridge among them, which listens on
//     it too.
//   - The metrics scrapers TenantMetricsScrapers names, on the ports each lists
//     or, listing none, on any port, since a tenant's metrics port is its own
//     chart's business. A metrics scrape is ingress; without it the tenant's
//     own series stop arriving, which reads as a quiet workload rather than as a
//     blocked one. The list is a chart value, not the collector's namespace: the
//     collector that receives OTLP is not always the one that scrapes, and the
//     catalog's scrapes come from its node agent in a namespace of its own.
//
// Vanilla NetworkPolicy on both engines, with no cilium twin: the tenant EGRESS
// policy needs one only because the Pod Identity endpoint is a cilium host
// entity that a vanilla ipBlock cannot express. Nothing here names an entity
// outside the standard API, and Cilium enforces standard NetworkPolicy, so one
// object covers both.
func (r *PlatformReconciler) ensureTenantIngressPolicy(ctx context.Context, p *platformv1alpha1.Platform) error {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tenant-ingress",
			Namespace: PlatformNamespace(p),
		},
	}
	tcp := corev1.ProtocolTCP
	gatewayPort := intstr.FromInt(8080)
	// The gateway, from this namespace only. A peer with no NamespaceSelector
	// means "this namespace".
	gateway := networkingv1.NetworkPolicyIngressRule{
		From: []networkingv1.NetworkPolicyPeer{{
			PodSelector: &metav1.LabelSelector{},
		}},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: &tcp, Port: &gatewayPort},
		},
	}
	// Then the metrics scrapes, from the pods TenantMetricsScrapers names.
	ingress := append([]networkingv1.NetworkPolicyIngressRule{gateway}, scraperRules(r.TenantMetricsScrapers)...)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = r.labelsForPlatform(p)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{}, // all pods in the tenant namespace
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     ingress,
		}
		return nil
	})
	return err
}

// ensureGatewayEgressPolicy grants the model gateway's Envoy outbound TLS, which
// is how it reaches Bedrock, and which the tenant's application and fleet pods do
// not get.
//
// The tenant egress policy selects every pod in the namespace and allows DNS,
// the gateway, the OTel collector and the Pod Identity endpoint — nothing on
// 443. The gateway lives in that namespace, so without this second policy it
// is denied the only call it exists to make, and every model request fails
// while the Gateway reports itself healthy.
//
// A separate policy rather than another rule on the shared one: network
// policies are additive, so selecting just the Envoy pods gives the gateway
// outbound TLS and leaves application pods without it. That is what makes the
// gateway an application's only route to a model — enforced by the network, not
// by asking applications to prefer it. Widening the tenant list instead would
// hand every pod a direct path to Bedrock. Sandbox pool and session pods have
// that path already: sandboxEgressRules opens 443 to them for agent tool calls.
//
// The selector is the three labels Envoy Gateway puts on its proxy pods, and any
// pod in the namespace can carry labels. So the policy selects the gateway alone
// only while an admission policy holds those labels to Envoy Gateway's own
// chain, on create and on update, in an object's labels and in its pod template:
// in a tenant namespace, a Deployment carrying them only from Envoy Gateway's
// ServiceAccount, a ReplicaSet only from the deployment controller, and a Pod
// only from the ReplicaSet controller. Without one, a pod a tenant ships wearing
// them takes this policy's TCP 443, and with the tenant's role a direct path to
// Bedrock past the gateway's guardrail and rate limits. ADR 0003 tracks that
// policy.
//
// Emitted on non-cilium clusters only; ensureGatewayCiliumEgress is the twin.
func (r *PlatformReconciler) ensureGatewayEgressPolicy(ctx context.Context, p *platformv1alpha1.Platform) error {
	if r.NetworkEngine == NetworkEngineCilium {
		return nil
	}
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gateway-egress",
			Namespace: PlatformNamespace(p),
		},
	}
	tcp := corev1.ProtocolTCP
	tlsPort := intstr.FromInt(443)
	otlpGRPC := intstr.FromInt(otlpGRPCPort)
	otlpHTTP := intstr.FromInt(otlpHTTPPort)
	xdsPort := intstr.FromInt(envoyGatewayXDSPort)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = r.labelsForPlatform(p)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"app.kubernetes.io/name":       "envoy",
				"app.kubernetes.io/component":  "proxy",
				"app.kubernetes.io/managed-by": "envoy-gateway",
			}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					// No peer: any destination, on 443 only. Scoped to the port
					// rather than a Bedrock address because on PrivateLink the
					// endpoint resolves to an in-VPC IP that varies per cluster.
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &tlsPort}},
				},
				{
					// xDS, to Envoy Gateway's control plane. Not covered by
					// the 443 rule above: xDS is plaintext gRPC on 18000, to a
					// namespace the tenant otherwise has no route to. Without
					// it the proxy never receives a listener and the Gateway
					// never reports Programmed — see the constant's comment.
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"kubernetes.io/metadata.name": envoyGatewayNamespace},
						},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &xdsPort}},
				},
				{
					// The gateway's own telemetry. It records the routing
					// decision — route name, resolved model, tokens, guardrail
					// applied, and requests it refused before Bedrock ever saw
					// them — none of which appears in Bedrock's invocation log.
					// Without this rule the extproc exports into a closed
					// egress and the ledger is empty, with nothing unhealthy
					// to notice.
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"kubernetes.io/metadata.name": collectorNamespace},
						},
					}},
					Ports: []networkingv1.NetworkPolicyPort{
						{Protocol: &tcp, Port: &otlpGRPC},
						{Protocol: &tcp, Port: &otlpHTTP},
					},
				},
			},
		}
		return nil
	})
	return err
}

// ensureTenantCiliumEgress emits the tenant egress CiliumNetworkPolicy on
// cilium clusters (the default). It carries the same allow-list as the k8s NP
// PLUS egress to the EKS Pod Identity creds endpoint (169.254.170.23:80, the
// reserved host entity a vanilla NetworkPolicy can't match) — without it every
// tenant-runtime pod silently fails to obtain AWS credentials. No-op on the
// kubernetes engine, where ensureNetworkPolicy's k8s NetworkPolicy applies.
func (r *PlatformReconciler) ensureTenantCiliumEgress(ctx context.Context, p *platformv1alpha1.Platform) error {
	if r.NetworkEngine != NetworkEngineCilium {
		return nil
	}
	return ensureCiliumEgress(ctx, r.Client, PlatformNamespace(p), "tenant-egress", map[string]interface{}{}, r.labelsForPlatform(p), false, datastoreEgressPorts(p), awsServiceFQDNs(p, r.IAMCfg.Region))
}
