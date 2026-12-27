/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PlatformSpec defines the desired state of a Platform — a tenancy boundary
// hosting one or more AgentFleets, with its own budget, identity, and
// guardrails.
type PlatformSpec struct {
	// DisplayName is a human-readable name for dashboards and CLI output.
	// +optional
	DisplayName string `json:"displayName,omitempty"`

	// Persona drives default values for AgentFleet, ModelGateway, and
	// dashboards. One of: sales-ops, support, finance, ops, founder, eng,
	// marketing, legal, generic.
	// +kubebuilder:validation:Enum=sales-ops;support;finance;ops;founder;eng;marketing;legal;generic
	// +kubebuilder:default=generic
	Persona string `json:"persona"`

	// Tenant is the owning Tenant CR (one Tenant can own multiple Platforms).
	Tenant string `json:"tenant"`

	// Budget references a BudgetPolicy CR in the same namespace.
	Budget BudgetRef `json:"budget"`

	// Identity controls how the tenant role is named + which Bedrock models are
	// reachable.
	Identity IdentitySpec `json:"identity"`

	// Compliance is the posture this Platform declares, audited by
	// `cloudgov platform audit` rather than enforced by this operator.
	// +optional
	Compliance ComplianceSpec `json:"compliance,omitempty"`

	// Isolation is the workload-isolation tier:
	//   - namespace (default): namespace RBAC + default-deny NetworkPolicy +
	//     ResourceQuota + PSS-restricted, tenant workloads on the host API server.
	//   - vcluster: the same host-side containment PLUS a per-Platform virtual
	//     cluster, so tenant code that talks to the Kubernetes API talks to its own
	//     API server, not the host's (API-server-level isolation — NOT kernel/node
	//     isolation; see docs/adr/0008-vcluster-isolation-tier.md and SECURITY.md).
	//
	// Immutable: switching tiers on a live Platform is a migration (it would strand
	// the virtual cluster and its synced host objects), so the tier is fixed at
	// create time. Re-declare the Platform to change it. Enforced at admission by
	// the CEL transition rule below — an invalid tier flip fails the apply rather
	// than silently half-reconciling.
	// +kubebuilder:validation:Enum=namespace;vcluster
	// +kubebuilder:default=namespace
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="isolation is immutable; re-create the Platform to change its isolation tier"
	// +optional
	Isolation string `json:"isolation,omitempty"`

	// Attribution opts the Platform into per-session human attribution. When
	// set, the operator provisions a session role — assumable by the tenant
	// role with the operator carried as STS SourceIdentity, scoped to the
	// tenant baseline (Bedrock invoke) and NOT broad sts:AssumeRole — plus a
	// ClusterRole letting the tenant ServiceAccount impersonate the named
	// operators at the apiserver. fab's role-session entrypoint consumes both,
	// so an agent's AWS + Kubernetes actions attribute to a named human.
	// nil = unattributed (the default).
	// +optional
	Attribution *AttributionSpec `json:"attribution,omitempty"`

	// Datastores declares the tenant's stateful substrate — the databases,
	// buckets, queues, caches, and streams it needs. Each entry is a declaration,
	// not a hand-written component: the tenant-substrate tofu module provisions
	// the heavy resource from this same list and the operator generates the
	// scoped IAM policy that reaches it, so adding a tenant never means authoring
	// a landing-zone component. Empty for a Platform with no stateful needs.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=24
	Datastores []DatastoreSpec `json:"datastores,omitempty"`
}

// AttributionSpec configures per-session human attribution for a Platform. See
// github.com/nanohype/fab docs/attribution.md for the consumer side.
type AttributionSpec struct {
	// Operators is the set of human identities (e.g. email addresses) a
	// session in this Platform may act as. Each value becomes both an allowed
	// STS SourceIdentity on the session role's trust policy and a resourceNames
	// entry on the impersonate ClusterRole, so the SAME string binds the AWS
	// and Kubernetes audit records. Use a canonical form (a lowercased email);
	// it must byte-match the operator's own RBAC subject name.
	//
	// The pattern is a privilege boundary, not a formatting preference. Each
	// entry is copied verbatim into the resourceNames of a ClusterRole granting
	// `impersonate` on core users (platform_rbac.go), and the operator writes
	// that ClusterRole holding unrestricted `impersonate` itself — which is what
	// lets it grant a subset rather than needing the `escalate` verb, and is
	// also what means the apiserver's RBAC escalation-prevention cannot reject
	// any value this field carries. The apiserver checks the WRITER's
	// permissions, and the writer holds them all; nothing downstream re-reads
	// this field with a narrower eye. So an unconstrained field is a path from
	// "may create a Platform CR" to "may act as any identity the cluster
	// authenticates".
	//
	// Excluding ':' is the specific mitigation, and it is why the pattern is not
	// merely an email shape: every built-in Kubernetes principal is
	// colon-prefixed (system:admin, system:kube-controller-manager,
	// system:serviceaccount:<ns>:<name>), so a character class without ':'
	// cannot name one whatever else it permits. What the pattern does NOT do is
	// stop a Platform author naming a real human administrator's own address —
	// that residual is a question of who may create a Platform CR, and belongs
	// to the admission policy on this CRD rather than to a field marker.
	//
	// MaxItems is the session-role trust policy's budget: every entry is also an
	// sts:SourceIdentity condition value on that document, which IAM caps at
	// 2,048 characters.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=254
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9][a-z0-9._%+-]*@[a-z0-9][a-z0-9.-]*\.[a-z]{2,}$`
	Operators []string `json:"operators"`

	// SessionRoleMaxDurationSeconds caps the assumed session lifetime. Because
	// the caller is the tenant role, AWS STS role chaining hard-caps a
	// chained session at 3600s regardless of this value; larger values only
	// matter if the caller ever changes. Defaults to 3600.
	// +kubebuilder:validation:Minimum=900
	// +kubebuilder:validation:Maximum=43200
	// +kubebuilder:default=3600
	// +optional
	SessionRoleMaxDurationSeconds *int32 `json:"sessionRoleMaxDurationSeconds,omitempty"`
}

// BudgetRef points at a BudgetPolicy by name.
type BudgetRef struct {
	Name string `json:"name"`
}

// Capability is a managed AWS capability the datastore vocabulary does not
// cover. Declaring one drives an operator-generated `capability-access` inline
// policy on the tenant role, scoped by the same <env>-<platform> naming
// convention the datastore policy uses — so a capability is a statement of
// need, not a hand-written managed policy the tenant references by ARN.
//
//	ses                  -> ses:SendEmail scoped by a ses:FromAddress condition
//	                        to the tenant's sending domain. The verified sending
//	                        identity itself is account-level mail infra
//	                        (landing-zone), not provisioned here.
//	eventBridgeScheduler -> scheduler:*Schedule on the tenant's own schedules
//	                        plus an operator-minted <cluster>-<platform>-scheduler-invoke
//	                        role (trusted by scheduler.amazonaws.com, allowed to
//	                        SendMessage to the tenant's own queue datastores) that
//	                        the tenant passes when creating a schedule.
//
// +kubebuilder:validation:Enum=ses;eventBridgeScheduler
type Capability string

// The capability vocabulary. Each maps to the operator-generated grants
// documented on Capability.
const (
	CapabilitySES                  Capability = "ses"
	CapabilityEventBridgeScheduler Capability = "eventBridgeScheduler"
)

// IdentitySpec wires the per-Platform tenant role. The controller reconciles a
// `bedrock-model-scoping` inline policy onto the tenant role (and the
// attribution session role, when spec.attribution is set) that denies the
// Bedrock model-invoke actions (InvokeModel, InvokeModelWithResponseStream,
// InvokeModelWithBidirectionalStream, Converse, ConverseStream) on every
// resource outside the set that AllowedModels / AllowedModelFamilies expand
// to. The list is the Deny's Action array and must name every action the
// baseline's InvokeModel* grant reaches: an action the Allow covers and the
// Deny omits is an unscoped path to any model. The baseline policy's broad
// invoke grant is thereby narrowed to exactly the declared models; when
// neither field is set the policy denies all model invocation
// (deny-by-default).
// +kubebuilder:validation:XValidation:rule="!(has(self.allowedModels) && size(self.allowedModels) > 0 && has(self.allowedModelFamilies) && size(self.allowedModelFamilies) > 0)",message="allowedModels and allowedModelFamilies are mutually exclusive"
type IdentitySpec struct {
	// AllowedModels is the list of Bedrock model IDs or cross-region
	// inference-profile IDs (e.g. "anthropic.claude-sonnet-4-6",
	// "us.anthropic.claude-sonnet-4-6-v1:0") the role may invoke. The
	// controller expands each entry into its foundation-model ARN pattern plus
	// the matching inference-profile ARN pattern (a `us.` profile fans out to
	// foundation models across regions, so both are granted together) and
	// reconciles them into the role's bedrock-model-scoping policy. Scopes
	// tighter than a family; mutually exclusive with AllowedModelFamilies.
	//
	// The pattern is the load-bearing marker, not the count. Each entry is
	// expanded into the NotResource list of a Deny statement
	// (platform_model_scoping.go modelScopingPolicyDoc), so an entry is an
	// EXCLUSION from the deny rather than an addition to an allow: the wider an
	// entry matches, the less the scoping policy denies. An unconstrained field
	// therefore inverts under a wildcard — "*" expands to
	// foundation-model/* plus inference-profile/us.*, which excludes every
	// model from the Deny and leaves the baseline's wildcard Allow governing
	// unopposed. AllowedModelFamilies is closed the same way by its enum.
	//
	// Refusing the star form is not enough, because the expansion appends one:
	// every entry reaches IAM as <entry>*, so an entry that stops short of a
	// whole model ID is a family prefix written without a star.
	// "anthropic.claude" excludes every Anthropic model from the Deny; the
	// entry the author typed names one. The pattern therefore requires the
	// three parts a Bedrock model ID has — a vendor segment, a name, and a
	// version token (a hyphen-separated token opening with a digit or v<digit>,
	// optionally carrying a :<n> revision). A vendor plus a partial name has no
	// version token and is refused.
	//
	// The vendor segment's three-character minimum is the other half, and it is
	// about the geo alternation rather than about vendors: no Bedrock vendor is
	// shorter than three characters, while "us", "eu", "jp" and "au" are two.
	// Without the minimum, "us.a" parses here as vendor "us" and name "a" and is
	// admitted, while expandModelResources reads the same string as the
	// cross-region prefix "us." over model "a" and mints foundation-model/a* —
	// one letter of the alphabet per entry, and the alphabet fits inside
	// MaxItems. The minimum removes that parse.
	//
	// The marker cannot close the case completely: the longer geo tokens
	// ("apac", "global", "us-gov") satisfy the vendor class, and RE2 — the
	// engine the apiserver compiles this with — has no negative lookahead to
	// forbid them there. expandModelResources re-derives the geo prefix from
	// its own vocabulary and rejects an entry whose remainder is not a model
	// ID, so the two parses cannot disagree at the point the policy is written.
	// That check is also what holds when the operator runs against a Platform
	// CRD older than itself — the state a chart shipping CRDs in its crds/
	// directory leaves behind, because Helm installs those once and never
	// updates them on upgrade.
	//
	// MaxItems is derived from the inline-policy budget, not chosen: an inline
	// role policy caps at 10,240 characters and each entry renders two ARNs of
	// roughly 160 characters together, so 32 entries cannot overflow the
	// document the way an unbounded list would — a LimitExceeded at reconcile
	// on a Platform that stays Provisioning.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=128
	// +kubebuilder:validation:items:Pattern=`^((us-gov|us|eu|apac|jp|au|global)\.)?[a-z][a-z0-9-]{2,}\.[a-z0-9][a-z0-9-]*-(v?[0-9][a-z0-9-]*)(:[0-9]+)?$`
	// +optional
	AllowedModels []string `json:"allowedModels,omitempty"`

	// AllowedModelFamilies (e.g. ["anthropic", "amazon-nova"]) is expanded by
	// the controller at reconcile time into the family's foundation-model ARN
	// pattern (arn:<partition>:bedrock:*::foundation-model/<prefix>*) and, for
	// families with cross-region inference profiles (anthropic, amazon-nova,
	// meta, mistral), the `us.` inference-profile ARN pattern
	// (arn:<partition>:bedrock:<region>:<account>:inference-profile/us.<prefix>*),
	// then reconciled into the role's bedrock-model-scoping policy. Leaving
	// both this and AllowedModels empty denies all Bedrock model invocation
	// for the Platform's roles.
	// +kubebuilder:validation:items:Enum=anthropic;amazon-nova;amazon-titan;meta;mistral;cohere;stability
	// +optional
	AllowedModelFamilies []string `json:"allowedModelFamilies,omitempty"`

	// ExtraPolicyArns are managed IAM policies attached on top of the baseline.
	//
	// Every sibling on this struct is bounded — DirectSecretReads by count, length
	// and pattern, AllowedModels the same way, Capabilities by count,
	// AllowedModelFamilies by enum — and this one governs which managed IAM
	// policies get attached to the tenant role, so it is the field where an
	// unbounded value costs the most.
	//
	// MaxItems=9 keeps the role inside AWS's default quota. "Managed policies per
	// role" is 10 by default (raisable to 25), and the operator attaches the tenant
	// baseline itself (platform_iam.go reconcileManagedPolicies), so nine declared
	// entries is the most that can be satisfied without a quota increase. Past that
	// the attach fails at reconcile — a LimitExceeded the author never sees, on a
	// Platform that stays Provisioning. Bounding it here puts the failure at
	// admission, where the person who typed it is looking.
	//
	// The pattern is an IAM POLICY arn specifically. Without it this field accepts
	// any string, and the operator hands whatever it holds to AttachRolePolicy —
	// so a typo becomes a reconcile error and an ARN of the wrong service becomes
	// one too, both discovered long after apply. Both partitions and both policy
	// owners are allowed: `arn:aws:iam::aws:policy/ReadOnlyAccess` (AWS-managed) and
	// `arn:aws:iam::123456789012:policy/team/MyPolicy` (customer-managed, path
	// optional).
	// +kubebuilder:validation:MaxItems=9
	// +kubebuilder:validation:items:MaxLength=2048
	// +kubebuilder:validation:items:Pattern=`^arn:aws[a-z-]*:iam::(aws|[0-9]{12}):policy/[A-Za-z0-9+=,.@_/-]+$`
	// +optional
	ExtraPolicyArns []string `json:"extraPolicyArns,omitempty"`

	// Capabilities are managed AWS capabilities outside the datastore vocabulary
	// (SES send, EventBridge Scheduler). Each drives an operator-generated
	// `capability-access` inline policy — and, for eventBridgeScheduler, a minted
	// scheduler-invoke role — so a tenant declares what it needs rather than
	// referencing a hand-written managed policy through extraPolicyArns.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	Capabilities []Capability `json:"capabilities,omitempty"`

	// DirectSecretReads names the application secrets this Platform's pods read
	// directly through the pod role via the AWS SDK, each a name under the
	// tenant's own <platform>/<env>/ prefix in Secrets Manager (e.g.
	// "grafana/oncall-webhook-hmac"). The controller grants
	// secretsmanager:GetSecretValue/DescribeSecret on exactly those secrets in
	// the tenant-secrets inline policy — no prefix wildcard. This is how a
	// tenant's pods read its own application secrets: from operator 0.8.2 its
	// Applications may write no External Secrets kind, since each reaches
	// Secrets Manager with the External Secrets controller's own identity.
	// Leaving this empty means the tenant role holds no grant on any
	// *application* secret. It is not the whole Secrets Manager story: a
	// relational datastore separately grants read on the one RDS-managed master
	// secret its own Aurora cluster owns, resolved from the ARN the
	// tenant-substrate component publishes — never a prefix, since every Aurora
	// master secret in the account shares one.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9][A-Za-z0-9/_+=.@-]*$`
	// +optional
	DirectSecretReads []string `json:"directSecretReads,omitempty"`
}

// ComplianceSpec is the compliance posture a Platform declares.
//
// These are declarations, not switches. This operator provisions nothing
// differently because a flag here is set; `cloudgov platform audit` is what
// reads them, checking the rest of the declaration is consistent with the
// posture and reporting a finding where it is not.
//
// The controls themselves are substrate and run for every Platform regardless:
// Bedrock invocation logging, the EventBridge archive, CloudTrail, CMK
// encryption at rest, and per-tenant isolation. Running a regulated workload
// takes more than a flag here — HIPAA in particular requires a BAA with AWS.
type ComplianceSpec struct {
	// HIPAA marks the Platform as handling PHI. One audited invariant: a
	// Platform whose Tenant sets hipaa must set it too.
	// +optional
	HIPAA bool `json:"hipaa,omitempty"`

	// SOC2 marks the Platform as in SOC 2 audit scope. Two audited invariants:
	// the referenced BudgetPolicy must have killSwitchEnabled, and a Platform
	// whose Tenant sets soc2 must set it too.
	// +optional
	SOC2 bool `json:"soc2,omitempty"`
}

// PlatformStatus captures the controller's view of the world.
type PlatformStatus struct {
	// Phase: Pending, Provisioning, Ready, Suspended, Failed.
	// +optional
	Phase string `json:"phase,omitempty"`

	// IamRoleArn is the per-Platform tenant role created by the controller.
	// Tenant pods receive its credentials through the Pod Identity association
	// reported in status.podIdentity.
	// +optional
	IamRoleArn string `json:"iamRoleArn,omitempty"`

	// PermissionsBoundaryArn is the permissions boundary the operator is
	// configured to create status.iamRoleArn with. It comes from that
	// configuration and never from the role, so an audit that compares the two
	// finds a role that carries another boundary, or none. Each pass that
	// finishes writes it together with status.iamRoleArn. Empty next to that
	// ARN means it is not recorded yet, never that the role needs no boundary.
	// +optional
	PermissionsBoundaryArn string `json:"permissionsBoundaryArn,omitempty"`

	// SessionRoleArn is the per-Platform attribution session role, created when
	// spec.attribution is set. Empty when attribution is off.
	// +optional
	SessionRoleArn string `json:"sessionRoleArn,omitempty"`

	// EvalRoleArn is the per-Platform role the Platform's eval runs hold, bound
	// by EKS Pod Identity to the eval ServiceAccount the EvalIdentityReady
	// condition names. A reconcile writes it as soon as it holds the role,
	// created or found under the tenant path, and binds the role only once that
	// write has succeeded. It is kept until the finalizer has read the role and
	// is about to delete it. While it is set, a refused read of the role holds
	// the finalizer instead of releasing it, and the finalizer removes the eval
	// identity whether or not the eval runtime is still configured. Empty until
	// a reconcile holds the role.
	// +optional
	EvalRoleArn string `json:"evalRoleArn,omitempty"`

	// EvalNamespace is the eval runtime namespace holding the eval
	// ServiceAccount and the Pod Identity association that bind
	// status.evalRoleArn. It is written in the same status write as
	// status.evalRoleArn and cleared with it. A reconcile that finds the eval
	// runtime configured with another namespace removes the account and its
	// association from this one before it records the other, and the finalizer
	// removes them from this namespace, so a runtime namespace that moves or is
	// unconfigured after the identity was minted leaves no association naming
	// the role behind.
	// +optional
	EvalNamespace string `json:"evalNamespace,omitempty"`

	// Namespace is the tenant namespace the controller provisioned.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// ObservedGeneration is the last spec.generation the controller reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// SuspendedAt is the timestamp at which the kill-switch fired. When
	// non-nil the operator stops reattaching the baseline IAM policy and
	// the AgentFleetReconciler scales fleets to zero. Resets to nil only
	// when ops clears the iam:TagRole 'platform.nanohype.dev/suspended'
	// marker on the tenant role.
	// +optional
	SuspendedAt *metav1.Time `json:"suspendedAt,omitempty"`

	// SuspendedReason carries the kill-switch's reason (e.g.
	// 'budget-exceeded'). Same lifecycle as SuspendedAt.
	// +optional
	SuspendedReason string `json:"suspendedReason,omitempty"`

	// Conditions follows the standard kubernetes pattern.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Datastores reports per-datastore observed state, separate from the
	// top-level Phase: a Platform is Ready once its namespace, quota, and
	// identity are live, while each datastore reports its own readiness here so a
	// still-creating Aurora cluster does not gate the tenant's Ready (T6).
	// +optional
	// +listType=map
	// +listMapKey=name
	Datastores []DatastoreStatus `json:"datastores,omitempty"`

	// PodIdentity reports the EKS Pod Identity association that binds this
	// tenant's ServiceAccount to status.iamRoleArn. Empty until the association
	// is reconciled (and on the suspended path, which skips AWS writes — the
	// last observed binding is preserved rather than cleared).
	// +optional
	PodIdentity *PodIdentityStatus `json:"podIdentity,omitempty"`

	// GatewayPodIdentity reports the second association the operator creates
	// for this tenant's role: the one binding the ModelGateway's Envoy
	// ServiceAccount, <platform>-gateway in the tenant namespace, to
	// status.iamRoleArn. Envoy Gateway creates and owns that ServiceAccount — it
	// refuses to run a gateway under one it does not own — so the gateway cannot
	// share tenant-runtime, and this binding is what keeps it invoking Bedrock as
	// the tenant. The ModelGateway reconciler renders no gateway until this is
	// set on a cluster that reports status.podIdentity, so an Envoy pod is never
	// admitted before its credentials exist. Same lifecycle as podIdentity.
	// +optional
	GatewayPodIdentity *PodIdentityStatus `json:"gatewayPodIdentity,omitempty"`
}

// PodIdentityStatus is the observed (namespace, serviceAccount) → role binding.
//
// It exists because the binding is not derivable from anything else on the CR.
// The trust policy carries no subject — under Pod Identity the constraint lives
// in the association, not the role — and the ServiceAccount the association
// targets is not always tenant-runtime: under spec.isolation: vcluster the
// syncer rewrites it to a translated host name whose algorithm (and hash
// truncation) is vcluster's, not ours. Publishing what the operator actually
// bound means an auditor reads one field instead of reimplementing that.
type PodIdentityStatus struct {
	// ClusterName is the EKS cluster the association lives on. Associations are
	// cluster-scoped resources, so this is required to look one up.
	// +optional
	ClusterName string `json:"clusterName,omitempty"`

	// Namespace is the host namespace the association targets — the tenant
	// namespace on both isolation tiers.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// ServiceAccount is the host ServiceAccount name the association targets:
	// tenant-runtime under namespace isolation, the vcluster-translated host
	// name under vcluster isolation.
	// +optional
	ServiceAccount string `json:"serviceAccount,omitempty"`

	// RoleArn is the role the association vends. Always equal to
	// status.iamRoleArn at the moment it was written; reported separately so a
	// reader can tell a stale binding from a current one.
	// +optional
	RoleArn string `json:"roleArn,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=plat
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Persona",type=string,JSONPath=`.spec.persona`
// +kubebuilder:printcolumn:name="Tenant",type=string,JSONPath=`.spec.tenant`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="!has(self.spec.datastores) || self.spec.datastores.all(d, size(self.metadata.name) + size(d.name) <= 28)",message="platform name + datastore name must be <= 28 combined: they compose into S3 bucket and table/queue names as <env>-<name>-<datastore>-<account>-<suffix> against S3's 63-char ceiling (63 - env<=11 - account 12 - 4 separators - suffix<=8); the tenant-substrate module re-proves the exact env/account-aware length"

// Platform is the top-level tenancy CR. Namespaced so that BudgetPolicy,
// ModelGateway, AgentFleet, and EvalSuite references resolve in the same
// namespace by name. The operator provisions the tenant workload namespace
// (tenants-<platform-name>) separately at reconcile time; the Platform CR
// itself lives in whichever namespace the cluster admin places it (typically
// a management namespace such as eks-agent-platform).
type Platform struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PlatformSpec   `json:"spec,omitempty"`
	Status PlatformStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PlatformList is the list-form of Platform.
type PlatformList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Platform `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Platform{}, &PlatformList{})
}
