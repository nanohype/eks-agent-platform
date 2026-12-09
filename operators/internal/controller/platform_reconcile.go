/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

const (
	// finalizerName guards Platform deletion until the operator has cleaned
	// up resources outside the Platform's own namespace (tenant namespace,
	// ArgoCD AppProject) that the kube garbage collector can't reap via
	// OwnerReferences from a namespaced parent.
	finalizerName = "platform.nanohype.dev/platform-finalizer"

	// argoCDNamespace is where Argo CD lives; the AppProject for each
	// Platform is created here. Hardcoded to match the eks-gitops
	// convention rather than threading another config knob.
	argoCDNamespace = "argocd"

	// hostClusterServer is how Argo CD names the cluster it runs in: an
	// Application's destination, a project's destination and its
	// destinationServiceAccounts all match on it.
	hostClusterServer = "https://kubernetes.default.svc"
)

// PlatformNamespace returns the tenant workload namespace for a Platform.
// Distinct from the management namespace where the Platform CR itself lives
// (typically `eks-agent-platform`).
//
// The namespace name must fit the RFC 1123 label limit of 63 chars. A Platform
// name too long to fit behind the `tenants-` prefix is cut and suffixed with a
// short FNV-1a hash of the full name (boundedName), so it remains unique.
func PlatformNamespace(p *platformv1alpha1.Platform) string {
	return boundedName("tenants-", p.Name, "", 63)
}

// boundedName joins prefix, name and suffix and keeps the result within maxLen.
// A join that does not fit cuts name and appends "-" plus 8 hex digits of its
// FNV-1a hash before the suffix: two long names that share the cut prefix still
// map to different results (~32 bits of collision resistance), and the suffix
// survives intact, which matters because IAM grants and the kill-switch match
// role names on it. The tenant namespace and the eval ServiceAccount, held to
// Kubernetes' 63-character label limit, and the tenant, session, eval and
// scheduler-invoke role names, held to IAM's 64-character role-name limit, go
// through here, so they truncate alike.
//
// A prefix and suffix that leave no room for the hash yield a name over maxLen.
// The role-name prefix is the only one that varies, and on the AWS path, the
// only one that mints roles, the operator refuses at startup a cluster name
// that would leave a role name there (ValidateClusterName).
func boundedName(prefix, name, suffix string, maxLen int) string {
	full := prefix + name + suffix
	if len(full) <= maxLen {
		return full
	}
	budget := max(maxLen-len(prefix)-len(suffix)-boundedNameHashLen, 0)
	return fmt.Sprintf("%s%s-%08x%s", prefix, name[:budget], fnv1a64(name)&0xffffffff, suffix)
}

// boundedNameHashLen is what boundedName puts in place of the part of a name it
// cuts: a hyphen and 8 hex digits.
const boundedNameHashLen = len("-") + 8

// fnv1a64 implements FNV-1a 64-bit without importing hash/fnv — keeps the
// reconcile package free of additional stdlib imports for clarity.
func fnv1a64(s string) uint64 {
	const offset = 1469598103934665603
	const prime = 1099511628211
	h := uint64(offset)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime
	}
	return h
}

// labelsForPlatform returns the canonical label set every resource the
// operator creates on a Platform's behalf must carry. Drives:
//   - the NetworkPolicy podSelector for the tenant default-deny + egress
//     allow rules,
//   - the BudgetPolicy controller's tag-based spend attribution
//     (downstream of CUR / cost-pipeline),
//   - dashboard filtering on `agents.platform=<name>`.
func (r *PlatformReconciler) labelsForPlatform(p *platformv1alpha1.Platform) map[string]string {
	l := map[string]string{
		// resource-tagging required_by_surface.k8s — the four dimensions every
		// object on the stack carries. managed-by and component name the
		// lifecycle owner and the workload role; environment and team are what
		// a cost or ownership rollup groups on, and a rollup cannot recover a
		// dimension that was never stamped.
		"app.kubernetes.io/managed-by": "eks-agent-platform",
		"app.kubernetes.io/component":  "tenant",
		labelEnvironment:               r.IAMCfg.Environment,
		labelTeam:                      p.Spec.Tenant,

		"app.kubernetes.io/part-of": "eks-agent-platform",
		LabelPlatform:               p.Name,
		LabelTenant:                 p.Spec.Tenant,
		LabelPersona:                p.Spec.Persona,
	}
	// A label VALUE may not be empty on the API server's rules, and the
	// operator runs without --environment on a dev cluster. Drop the key rather
	// than stamp "" — an absent dimension is recoverable by re-labelling, and a
	// rejected object is a Platform that does not reconcile at all.
	for k, v := range l {
		if v == "" {
			delete(l, k)
		}
	}
	return l
}

// ensureNamespace creates (or updates labels on) the tenant workload
// namespace. PSS=restricted is enforced at admission so tenant pods can't
// escalate privilege; the namespace is NOT owned by the Platform CR (a
// namespaced parent can't cascade-delete a cluster-scoped child via
// OwnerReferences), so cleanup goes through the finalizer on the Platform.
func (r *PlatformReconciler) ensureNamespace(ctx context.Context, p *platformv1alpha1.Platform) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: PlatformNamespace(p)}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, ns, func() error {
		if ns.Labels == nil {
			ns.Labels = map[string]string{}
		}
		for k, v := range r.labelsForPlatform(p) {
			ns.Labels[k] = v
		}
		// Pod Security Standards — restricted profile enforced at admission.
		// Audit + warn match enforce so escape attempts surface in events.
		const pssLevel = "restricted"
		ns.Labels["pod-security.kubernetes.io/enforce"] = pssLevel
		ns.Labels["pod-security.kubernetes.io/audit"] = pssLevel
		ns.Labels["pod-security.kubernetes.io/warn"] = pssLevel
		return nil
	})
	return err
}

// ensureQuota installs a default ResourceQuota in the tenant namespace.
// Defaults are deliberately conservative; Platform.spec.quotas can override
// per-Platform once that field is wired through the spec.
func (r *PlatformReconciler) ensureQuota(ctx context.Context, p *platformv1alpha1.Platform) error {
	q := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tenant-default",
			Namespace: PlatformNamespace(p),
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, q, func() error {
		q.Labels = r.labelsForPlatform(p)
		q.Spec.Hard = corev1.ResourceList{
			corev1.ResourceRequestsCPU:    resource.MustParse("4"),
			corev1.ResourceRequestsMemory: resource.MustParse("16Gi"),
			corev1.ResourceLimitsCPU:      resource.MustParse("8"),
			corev1.ResourceLimitsMemory:   resource.MustParse("32Gi"),
			corev1.ResourcePods:           resource.MustParse("50"),
			corev1.ResourceServices:       resource.MustParse("20"),
			corev1.ResourceSecrets:        resource.MustParse("50"),
			corev1.ResourceConfigMaps:     resource.MustParse("50"),
		}
		return nil
	})
	return err
}

// ensureLimitRange sets sensible per-container defaults so pods that omit
// resources don't trip the ResourceQuota.
func (r *PlatformReconciler) ensureLimitRange(ctx context.Context, p *platformv1alpha1.Platform) error {
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tenant-default",
			Namespace: PlatformNamespace(p),
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, lr, func() error {
		lr.Labels = r.labelsForPlatform(p)
		lr.Spec.Limits = []corev1.LimitRangeItem{
			{
				Type: corev1.LimitTypeContainer,
				Default: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
				DefaultRequest: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
		}
		return nil
	})
	return err
}

// ensureNetworkPolicy installs the tenant default-deny + selective-allow
// egress policy. Matches the template that the bedrock-egress Helm chart
// publishes via ConfigMap; the operator embeds the template directly so
// reconciliation doesn't depend on a chart-installed ConfigMap.
//
// NetworkPolicy (same destinations, different podSelector). A shared
// helper would obscure the per-namespace vs per-fleet semantic.
//
//nolint:dupl // intentionally similar to agentfleet_reconcile.go's fleet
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
// restrict ingress at all — it is not a deny, it is an absence. AgentFleet,
// AgentSandbox and SandboxPool pods each carry their own deny-all ingress, so
// the gap was never the agent workloads: it was the tenant's own chart-deployed
// application pods, which are reachable from any pod on the cluster.
//
// A separate policy rather than another field on the shared one, for the reason
// ensureGatewayEgressPolicy already states: policies are additive, and the
// tenant chart ships its own NetworkPolicy declaring whatever ingress its
// application actually serves. Adding rules here would put the operator in the
// business of guessing that.
//
// Two exceptions, and they are the two that break silently if omitted:
//
//   - Same-namespace to the gateway. The tenant egress rule lets an application
//     pod SEND to its own Envoy, but a deny-all ingress on the Envoy refuses the
//     delivery, and the failure surfaces as model calls timing out against a
//     Gateway that reports healthy.
//   - The metrics scrapers TenantMetricsScrapers names, on any port, since a tenant's
//     metrics port is its own chart's business. A metrics scrape is ingress;
//     without it the tenant's own series stop arriving, which reads as a quiet
//     workload rather than as a blocked one. The list is a chart value, not the
//     collector's namespace: the collector that receives OTLP is not always
//     the one that scrapes, and the catalog's scrapes come from its node agent
//     in a namespace of its own.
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
	ingress := []networkingv1.NetworkPolicyIngressRule{{
		// The gateway, from this namespace only. A peer with no
		// NamespaceSelector means "this namespace".
		From: []networkingv1.NetworkPolicyPeer{{
			PodSelector: &metav1.LabelSelector{},
		}},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: &tcp, Port: &gatewayPort},
		},
	}}
	// Metrics scrapes, from the pods TenantMetricsScrapers names. No scrapers, no
	// rule: a rule with no source admits every source.
	if peers := scraperPeers(r.TenantMetricsScrapers); len(peers) > 0 {
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{From: peers})
	}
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

// ensureGatewayEgressPolicy grants the model gateway's Envoy the one thing no
// other tenant pod gets: outbound TLS, which is how it reaches Bedrock.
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
// gateway the only route to a model — enforced by the network, not by asking
// applications to prefer it. Widening the tenant list instead would hand every
// pod a direct path to Bedrock.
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
	return ensureCiliumEgress(ctx, r.Client, PlatformNamespace(p), "tenant-egress", map[string]interface{}{}, r.labelsForPlatform(p), false, datastoreEgressPorts(p), datastoreFQDNs(p, r.IAMCfg.Region))
}

// ensureAppProject creates an ArgoCD AppProject scoped to the tenant
// namespace so per-Platform ArgoCD Applications inherit the right sourceRepo
// allowlist and destination scope. Uses unstructured.Unstructured to avoid
// pulling the argoproj.io Go types into the operator's dep graph.
func (r *PlatformReconciler) ensureAppProject(ctx context.Context, p *platformv1alpha1.Platform) error {
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "argoproj.io",
		Version: "v1alpha1",
		Kind:    "AppProject",
	})
	ap.SetName(p.Name)
	ap.SetNamespace(argoCDNamespace)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, ap, func() error {
		labels := r.labelsForPlatform(p)
		ap.SetLabels(labels)
		sourceRepos := []interface{}{
			// Allow every nanohype org repo so a tenant Application can pull
			// its own chart + values (github.com/nanohype/<app>.git) through
			// this per-Platform AppProject, plus the operator's own charts.
			"https://github.com/nanohype/*",
			"oci://ghcr.io/nanohype/eks-agent-platform/charts/*",
		}
		destinations := []interface{}{
			map[string]interface{}{
				"namespace": PlatformNamespace(p),
				"server":    hostClusterServer,
			},
		}
		// The namespace tier grants no cluster-scoped resource rights — tenant apps
		// are namespaced-only.
		clusterResourceWhitelist := []interface{}{}
		// vcluster tier: the operator-declared vcluster Application pulls the
		// upstream vcluster chart, so its repo must be allow-listed here; and the
		// tenant's own app targets the registered vcluster destination, scoped so
		// this AppProject can deploy only into its own virtual cluster.
		vclusterDestination := p.Spec.Isolation == isolationVCluster && r.VClusterCfg.ChartRepoURL != ""
		if vclusterDestination {
			sourceRepos = append(sourceRepos, r.VClusterCfg.ChartRepoURL)
			destinations = append(destinations, map[string]interface{}{
				"namespace": "*",
				"server":    vclusterInClusterServer(p),
			})
			// The vcluster chart's only cluster-scoped resources are the syncer's
			// ClusterRole + ClusterRoleBinding; the AppProject must permit exactly
			// those two kinds or ArgoCD refuses the sync ("not permitted in
			// project"). Deliberately narrow — no CRDs, no other cluster-scoped
			// kinds — so the tier grants the minimum the vcluster install needs.
			clusterResourceWhitelist = []interface{}{
				map[string]interface{}{"group": "rbac.authorization.k8s.io", "kind": "ClusterRole"},
				map[string]interface{}{"group": "rbac.authorization.k8s.io", "kind": "ClusterRoleBinding"},
			}
		}
		spec := map[string]interface{}{
			"description":                fmt.Sprintf("AppProject for Platform %s (tenant %s)", p.Name, p.Spec.Tenant),
			"sourceRepos":                sourceRepos,
			"destinations":               destinations,
			"clusterResourceWhitelist":   clusterResourceWhitelist,
			"namespaceResourceWhitelist": []interface{}{map[string]interface{}{"group": "*", "kind": "*"}},
			"namespaceResourceBlacklist": tenantDeniedNamespacedKinds(),
			// The identity each destination's syncs run as once Argo CD's sync
			// impersonation is on; see platform_sync_identity.go.
			"destinationServiceAccounts": tenantDestinationServiceAccounts(p, vclusterDestination),
		}
		// Rollout holds. This write replaces the whole spec — SetNestedField
		// assigns wholesale at the leaf — so any syncWindow written here by a
		// second controller would be erased on the next tick. Rather than have
		// two writers contend for one field, the AppProject stays single-writer
		// and the hold is rendered from desired state: every SLOPolicy in this
		// Platform's namespace whose burn-rate hold is engaged contributes a deny
		// window. Idempotent by construction, and reversible — clearing
		// status.holdEngagedAt drops the key on the next reconcile, which the
		// SLOPolicy watch triggers immediately.
		windows, err := r.sloHoldWindows(ctx, p)
		if err != nil {
			return err
		}
		if len(windows) > 0 {
			spec["syncWindows"] = windows
		}
		return unstructured.SetNestedField(ap.Object, spec, "spec")
	})
	return err
}

// tenantDeniedNamespacedKinds is the deny half of the tenant's namespaced
// surface. The whitelist beside it stays {*, *} on purpose: a tenant deploys
// arbitrary application resources and nobody holds the list of what they ship,
// so an allow-list of kinds would fail at admission naming a kind rather than a
// policy, for workloads that were never the concern.
//
// The concerns are the gateway data plane, Cilium's policy and External
// Secrets.
//
// A tenant declares a ModelGateway CR and the operator renders the Gateway, its
// AIGatewayRoute, the AIServiceBackends and the policies; nothing a tenant ships
// creates those kinds directly. With {*, *} alone a tenant's Application could
// create an HTTPRoute or AIGatewayRoute in its OWN namespace naming another
// tenant's Gateway as parentRef — Gateway API permits a cross-namespace parent,
// and the destination scoping does not stop it because the object never leaves
// the tenant's namespace. The listener's allowedRoutes: Same closes that, and
// this closes the step before it: with no route kind creatable, there is
// nothing to attach.
//
// The operator's network policies select every pod in the tenant namespace, in
// both directions, and a CiliumNetworkPolicy a tenant ships is evaluated with
// them. An allow rule widens them: one allowing every egress destination would
// let a model call leave without passing the tenant's gateway, so neither its
// guardrail nor its attribution sees it, and would lift the sandbox pods'
// exclusion of the instance metadata endpoint. A deny rule, which Cilium applies
// ahead of any allow, narrows them, and could cut a workload's telemetry off. No
// tenant contract ships a Cilium kind.
//
// Every External Secrets kind reaches Secrets Manager with the External
// Secrets controller's own Pod Identity role, past the tenant's own secrets: an
// ExternalSecret naming a store that admits the namespace, a SecretStore of the
// tenant's own with an AWS provider and no auth, which falls back to that role,
// a PushSecret, which writes with it, and a generator, which can ask it for a
// credential. Any of them reaches what the controller can, another tenant's
// secrets included. The generators sit in groups of their own under the same
// domain, so the domain's groups are denied as two entries: the group itself,
// and every group under it. No store reads as a tenant's own role, so a tenant
// has none to point an ExternalSecret at: its pods read their own secrets
// through spec.identity.directSecretReads.
//
// NetworkPolicy stays creatable: the tenant chart ships its own, declaring the
// ingress its application serves (see ensureTenantIngressPolicy). One that
// declares egress widens the boundary as a Cilium allow rule would, but this
// list matches kinds, not content, so refusing it is admission control's job.
//
// Each group is denied whole: every kind in them is the operator's or the
// cluster's — the data plane, its backends and traffic policies, Cilium's
// policies and the network configuration it reads, and the External Secrets
// controller's stores and requests — so the group is the honest boundary, and
// it does not have to be revisited when one of them adds a kind.
//
// This constrains ArgoCD Applications in the tenant's project, whichever
// destination they sync to. The operator writes these objects through its own
// ClusterRole and is unaffected. A write made directly through the API is not
// an Application's, and only admission control refuses it.
func tenantDeniedNamespacedKinds() []interface{} {
	return []interface{}{
		// Gateway API itself: HTTPRoute, GRPCRoute, TCPRoute, TLSRoute,
		// UDPRoute, Gateway, ReferenceGrant, BackendTLSPolicy.
		map[string]interface{}{"group": "gateway.networking.k8s.io", "kind": "*"},
		// Envoy AI Gateway: AIGatewayRoute, AIServiceBackend,
		// BackendSecurityPolicy.
		map[string]interface{}{"group": "aigateway.envoyproxy.io", "kind": "*"},
		// Envoy Gateway extensions: EnvoyProxy, Backend, ClientTrafficPolicy,
		// BackendTrafficPolicy. EnvoyProxy is the one that would otherwise let a
		// tenant restyle the proxy its own Gateway runs, and BackendTrafficPolicy
		// the one that would let it rewrite a rate limit.
		map[string]interface{}{"group": "gateway.envoyproxy.io", "kind": "*"},
		// Cilium: CiliumNetworkPolicy, and the Envoy, local-redirect and node
		// configuration beside it.
		map[string]interface{}{"group": "cilium.io", "kind": "*"},
		// External Secrets: ExternalSecret, SecretStore, PushSecret, and the
		// generators under generators.external-secrets.io. Argo CD matches a
		// group as a glob, and "*.external-secrets.io" does not match the bare
		// domain, hence both.
		map[string]interface{}{"group": "external-secrets.io", "kind": "*"},
		map[string]interface{}{"group": "*.external-secrets.io", "kind": "*"},
	}
}

// sloHoldWindows renders the deny syncWindows this Platform's AppProject should
// carry: one per SLOPolicy in the Platform's namespace that points at this
// Platform and has an engaged burn-rate hold.
//
// The SLO reconciler decides the hold and records it on its own status; this
// renders it. Keeping the decision and the write in different controllers is
// what lets the AppProject stay single-writer while the control loop still acts
// — see the file comment in slo_hold.go for why a second writer cannot work
// here. The SLO reconciler reads the window back to confirm the effect landed.
func (r *PlatformReconciler) sloHoldWindows(ctx context.Context, p *platformv1alpha1.Platform) ([]interface{}, error) {
	var policies governancev1alpha1.SLOPolicyList
	if err := r.List(ctx, &policies, client.InNamespace(p.Namespace)); err != nil {
		return nil, fmt.Errorf("list slopolicies in %s: %w", p.Namespace, err)
	}
	windows := make([]interface{}, 0, len(policies.Items))
	for i := range policies.Items {
		s := &policies.Items[i]
		if s.Spec.PlatformRef.Name != p.Name || s.Status.HoldEngagedAt == nil {
			continue
		}
		windows = append(windows, sloDenyWindow())
		// One window denies everything in the project, so a second engaged
		// policy would add nothing but noise to the spec.
		break
	}
	return windows, nil
}

// cleanupTenantResources removes resources outside the Platform's own
// namespace that the kube GC can't reap via OwnerReferences. Called from
// the finalizer flow when Platform.DeletionTimestamp is set.
func (r *PlatformReconciler) cleanupTenantResources(ctx context.Context, p *platformv1alpha1.Platform) error {
	// Delete the tenant namespace; cascades to ResourceQuota, LimitRange,
	// NetworkPolicy, and any agent pods.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: PlatformNamespace(p)}}
	if err := r.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete tenant namespace: %w", err)
	}

	// Delete the AppProject.
	ap := &unstructured.Unstructured{}
	ap.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "argoproj.io",
		Version: "v1alpha1",
		Kind:    "AppProject",
	})
	ap.SetName(p.Name)
	ap.SetNamespace(argoCDNamespace)
	if err := r.Delete(ctx, ap); err != nil && !apierrors.IsNotFound(err) {
		// AppProject CRD may not be installed (no Argo CD on this cluster).
		// Tolerate NoKindMatch in addition to NotFound.
		if !isNoKindMatch(err) {
			return fmt.Errorf("delete AppProject: %w", err)
		}
	}
	return nil
}

// isNoKindMatch returns true when the error indicates the cluster doesn't
// have the referenced CRD installed (Argo CD AppProject is optional).
func isNoKindMatch(err error) bool {
	if err == nil {
		return false
	}
	// apimachinery's typed predicate catches the missing-REST-mapping case
	// (NoKindMatchError / NoResourceMatchError); the string fallback covers
	// the rarer pre-mapping text some client paths surface.
	if apimeta.IsNoMatchError(err) {
		return true
	}
	return strings.Contains(err.Error(), "no matches for kind") ||
		strings.Contains(err.Error(), "no kind \"")
}

// fetchPlatform is a thin wrapper that returns NotFound vs other errors
// distinctly so the caller can choose between IgnoreNotFound and requeue.
func (r *PlatformReconciler) fetchPlatform(ctx context.Context, key types.NamespacedName) (*platformv1alpha1.Platform, error) {
	var p platformv1alpha1.Platform
	if err := r.Get(ctx, key, &p); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &p, nil
}
