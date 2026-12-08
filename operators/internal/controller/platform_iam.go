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
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"

	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
)

// Suspension marker tag keys written by the kill-switch Step Functions
// state machine (see terraform/components/kill-switch). When the operator
// sees `suspendedTag=true` on a tenant role it stops reattaching the
// baseline policy + propagates Suspended phase + reason to the Platform
// CR. The kill-switch is the authoritative writer; the operator only
// observes.
const (
	suspendedTag       = "platform.nanohype.dev/suspended"
	suspendedReasonTag = "platform.nanohype.dev/suspended-reason"
)

// suspensionFromTags reads the suspension marker tags from a role's
// tag list. Returns (true, reason) when the marker is set; (false, "")
// otherwise. Reason is best-effort — the SFN sets it; if the role was
// suspended manually (operator removed the policy + tagged), the reason
// may be empty.
func suspensionFromTags(tags []iamtypes.Tag) (bool, string) {
	suspended := false
	reason := ""
	for _, t := range tags {
		switch aws.ToString(t.Key) {
		case suspendedTag:
			if aws.ToString(t.Value) == "true" {
				suspended = true
			}
		case suspendedReasonTag:
			reason = aws.ToString(t.Value)
		}
	}
	return suspended, reason
}

// iamReconcileResult is the return shape of ensureIamRole: the tenant role ARN,
// the kill-switch state, and the Pod Identity binding that was reconciled. The
// PlatformReconciler propagates Suspended/Reason into status.suspendedAt +
// status.suspendedReason and PodIdentity into status.podIdentity.
type iamReconcileResult struct {
	RoleARN   string
	Suspended bool
	Reason    string

	// PodIdentity is nil whenever no association was reconciled this pass —
	// the nil-EKS path, and the suspended short-circuit, which returns before
	// any AWS write. Callers preserve the last published binding on nil rather
	// than clearing it.
	PodIdentity *platformv1alpha1.PodIdentityStatus

	// GatewayPodIdentity is the association binding the ModelGateway's Envoy
	// ServiceAccount to the same role, nil on exactly the paths PodIdentity is.
	GatewayPodIdentity *platformv1alpha1.PodIdentityStatus

	// UngrantedCapabilities lists capabilities the Platform declares that this
	// pass granted nothing for — a declaration whose substrate precondition is
	// absent. Empty on every path that returns before the capability policy is
	// built, including the suspended short-circuit, so callers distinguish "none
	// ungranted" from "not evaluated" by whether the pass reached that step.
	UngrantedCapabilities []platformv1alpha1.Capability

	// ScheduleGroup is what the schedule-group step reconciled, including a
	// tag convergence that failed without failing the step.
	ScheduleGroup scheduleGroupResult
}

// tenantRoleName returns the IAM role name minted for a Platform. Matches
// the contract documented in ADR 0003 and consumed by the kill-switch
// Step Functions state machine:
//
//	<cluster-name>-<platform.name>-tenant
//
// Cluster-scoped (not env-scoped) so two co-located clusters can host a Platform
// of the same name without their tenant roles colliding. Capped at 64 chars (IAM
// role-name limit); long platform names get hash-truncated like PlatformNamespace.
func tenantRoleName(clusterName string, p *platformv1alpha1.Platform) string {
	return boundedName(clusterName+"-", p.Name, tenantRoleSuffix, iamRoleNameMax)
}

// iamRoleNameMax is IAM's role-name length limit.
const iamRoleNameMax = 64

// The suffixes of the roles the operator mints for a Platform, each named
// <cluster-name>-<platform.name><suffix> through boundedName.
const (
	tenantRoleSuffix          = "-tenant"
	sessionRoleSuffix         = "-session"
	evalRoleSuffix            = "-eval"
	schedulerInvokeRoleSuffix = "-scheduler-invoke"
)

// MaxClusterNameLen is the longest cluster name with which every role name the
// operator derives fits IAM's limit. boundedName can cut a Platform name down to
// nothing but always keeps the hyphen and hash that stand in for it, so the
// bound is the limit less the cluster's own hyphen, that hash, and the longest
// role suffix.
const MaxClusterNameLen = iamRoleNameMax - len("-") - boundedNameHashLen - len(schedulerInvokeRoleSuffix)

// ValidateClusterName rejects a cluster name too long for every role name
// derived from it to fit IAM's role-name limit. On such a name, a Platform whose
// name boundedName has to cut gets a role name over that limit, whose
// CreateRole IAM refuses at reconcile time. main.go calls it at startup on the
// AWS path, the only one that mints roles, so the operator refuses the name
// before it mints anything.
func ValidateClusterName(name string) error {
	if len(name) > MaxClusterNameLen {
		return fmt.Errorf("cluster name %q is %d characters; the role names the operator derives from it "+
			"(<cluster-name>-<platform>%s the longest) fit IAM's %d-character limit only for cluster names of at most %d",
			name, len(name), schedulerInvokeRoleSuffix, iamRoleNameMax, MaxClusterNameLen)
	}
	return nil
}

// tenantPath is the IAM path the operator creates a Platform's tenant, session
// and eval roles under, normalized to the trailing slash IAM requires. The
// operator's own IAM grants on those roles are scoped to this path, so one of
// them created anywhere else is one it cannot manage afterwards. The
// scheduler-invoke role sits at the root path instead (schedulerInvokeRoleName).
func (c IAMConfig) tenantPath() string {
	path := orDefault(c.TenantIAMPath, "/eks-agent-platform/tenants/")
	if !strings.HasSuffix(path, "/") {
		path += "/"
	}
	return path
}

// assumeRolePolicyForPodIdentity returns the trust policy JSON for a role
// assumed through EKS Pod Identity. The principal is the EKS service; the Pod
// Identity agent vends this role's credentials to pods whose ServiceAccount is
// bound to it by a PodIdentityAssociation (see ensurePodIdentityAssociation).
// The (namespace, service-account) constraint lives in the association, not the
// trust policy — so the trust policy itself is fixed.
func assumeRolePolicyForPodIdentity() (string, error) {
	doc := map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{{
			"Effect":    "Allow",
			"Principal": map[string]any{"Service": "pods.eks.amazonaws.com"},
			"Action":    []string{"sts:AssumeRole", "sts:TagSession"},
		}},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		// json.Marshal of this statically-typed map (strings + string slices)
		// cannot fail; the branch is defensive, unreachable, and excluded.
		return "", fmt.Errorf("marshal trust policy: %w", err) //coverage:ignore unreachable — static policy document
	}
	return string(b), nil
}

// IAMConfig is the subset of operatorconfig.Config needed for IAM
// reconciliation. Decoupled from operatorconfig so the reconciler doesn't
// import that package directly (keeps the package graph simple).
type IAMConfig struct {
	TenantIAMPath           string
	TenantBaselinePolicyARN string
	// TenantPermissionsBoundaryARN, when set, is attached as the permissions
	// boundary on every tenant role the operator creates — capping a tenant
	// role's effective privileges regardless of which managed policies a
	// Platform CR requests. The operator's own IAM policy requires this
	// boundary on CreateRole/Attach, so it must be set on real clusters.
	TenantPermissionsBoundaryARN string
	// ClusterName is the EKS cluster the tenant Pod Identity association
	// targets. The operator binds the tenant ServiceAccount to its role with a
	// PodIdentityAssociation on this cluster, so it must be set on real clusters
	// (the EKS client errors without it).
	ClusterName string
	Environment string
	// Region is the operator's home region, used to mint the
	// inference-profile ARN patterns in the bedrock-model-scoping policy
	// (profiles are account+region resources). Empty wildcards the region.
	Region string

	// Org-dimension tag values for tenant roles (resource-tagging
	// standard, required tier). Sourced from the operator's deploy config
	// (AGENTS_COST_CENTER / _BUSINESS_UNIT / _DATA_CLASSIFICATION / _COMPLIANCE).
	// tenantRoleTags falls back to the landing-zone env.hcl defaults when these
	// are unset, so a tenant role always carries the keys cloudgov gates on.
	CostCenter         string
	BusinessUnit       string
	DataClassification string
	Compliance         string
}

// roleManagedBy is the ManagedBy tag value on every role the operator mints
// (tenantRoleTags).
const roleManagedBy = "eks-agent-platform"

// orDefault returns def when v is empty.
func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// tenantRoleTags builds the IAM tag set for a tenant role.
//
// It preserves the keys the rest of the system depends on and must not rename:
// PlatformId (the BudgetPolicy reconciler groups Cost Explorer by it), Tenant,
// and Persona. On top of those it carries the required-tier resource-tagging
// keys cloudgov gates on — Project, Repository, Component, Team, CostCenter,
// BusinessUnit, DataClassification, Compliance — plus Environment and ManagedBy.
// ManagedBy is "eks-agent-platform" (the operator owns these roles' lifecycle,
// unlike the opentofu-managed roles in landing-zone).
func tenantRoleTags(p *platformv1alpha1.Platform, cfg IAMConfig) []iamtypes.Tag {
	tag := func(k, v string) iamtypes.Tag {
		return iamtypes.Tag{Key: aws.String(k), Value: aws.String(v)}
	}
	return []iamtypes.Tag{
		// Load-bearing keys — PlatformId drives BudgetPolicy cost attribution.
		// Cluster-qualified by platformCostID, the same expression the reconciler
		// queries with: the bare Platform name names two different tenants once
		// two clusters share an account, and this tag is what a CUR row carries.
		tag(platformIDTagKey, platformCostID(cfg.ClusterName, p.Name)),
		tag("Tenant", p.Spec.Tenant),
		tag("Persona", p.Spec.Persona),
		// Required-tier resource-tagging keys.
		tag("Environment", cfg.Environment),
		tag("ManagedBy", roleManagedBy),
		tag("Project", "eks-agent-platform"),
		tag("Repository", "nanohype/eks-agent-platform"),
		tag("Component", "tenant-iam"),
		tag("Team", p.Spec.Tenant),
		tag("CostCenter", orDefault(cfg.CostCenter, "platform-engineering")),
		tag("BusinessUnit", orDefault(cfg.BusinessUnit, "engineering")),
		tag("DataClassification", orDefault(cfg.DataClassification, "internal")),
		tag("Compliance", orDefault(cfg.Compliance, "soc2")),
	}
}

// roleTagsWithComponent is tenantRoleTags with the Component tag set to
// component. Every other role the operator mints for a Platform carries the
// tenant role's tag set, so cost attribution and the cloudgov tag gate group it
// under the Platform, and Component is what tells the roles apart.
func roleTagsWithComponent(p *platformv1alpha1.Platform, cfg IAMConfig, component string) []iamtypes.Tag {
	tags := tenantRoleTags(p, cfg)
	for i := range tags {
		if aws.ToString(tags[i].Key) == "Component" {
			tags[i].Value = aws.String(component)
		}
	}
	return tags
}

// ensureIamRole creates (or no-ops if already present) the tenant role
// for a Platform, attaches the baseline policy, reconciles the
// bedrock-model-scoping inline policy from spec.identity, binds the tenant
// ServiceAccount to it via a Pod Identity association, and returns the
// role ARN.
//
// Idempotent: re-runs on the same Platform observe the role's existence
// via GetRole and skip CreateRole. Reads the kill-switch suspension tag
// (platform.nanohype.dev/suspended); when present, returns
// iamReconcileResult{Suspended: true} and SKIPS both the managed-policy
// reconcile and the model-scoping policy write so the operator doesn't
// fight the kill-switch by reattaching grants on every reconcile.
func (r *PlatformReconciler) ensureIamRole(ctx context.Context, p *platformv1alpha1.Platform, cfg IAMConfig) (iamReconcileResult, error) {
	if r.IAM == nil {
		// IAM client not wired (e.g., envtest path with no AWS creds).
		// Skip silently — AWS-side callers explicitly check IAM != nil.
		return iamReconcileResult{}, nil
	}
	name := tenantRoleName(cfg.ClusterName, p)

	// The tenant ServiceAccount (tenantSAName, created by this reconciler and
	// ensured again by the AgentFleet / AgentSandbox reconcilers) is bound to
	// this role by a Pod Identity association below; the trust policy itself is
	// the fixed EKS-service trust.
	trust, err := assumeRolePolicyForPodIdentity()
	if err != nil {
		// assumeRolePolicyForPodIdentity only errors on a marshal that cannot
		// fail (fixed document); unreachable, excluded from the floor.
		return iamReconcileResult{}, err //coverage:ignore unreachable — see assumeRolePolicyForPodIdentity
	}

	// Idempotency: GetRole first; if NotFound, CreateRole.
	getOut, getErr := r.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	if getErr == nil && getOut != nil && getOut.Role != nil {
		arn := aws.ToString(getOut.Role.Arn)
		suspended, reason := suspensionFromTags(getOut.Role.Tags)
		if suspended {
			// Kill-switch fired (or ops manually tagged the role).
			// Don't reattach the baseline and don't touch the
			// bedrock-model-scoping policy — the operator is observe-only
			// on a suspended role; any policy write here would fight the
			// kill-switch until the next SFN execution.
			return iamReconcileResult{RoleARN: arn, Suspended: true, Reason: reason}, nil
		}
		if err := r.reconcileManagedPolicies(ctx, name, cfg.TenantBaselinePolicyARN, p.Spec.Identity.ExtraPolicyArns); err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		if err := r.ensureModelScopingPolicy(ctx, name, arn, p.Spec.Identity, cfg); err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		if err := r.ensureDatastorePolicy(ctx, name, arn, p, cfg); err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		ungranted, err := r.ensureCapabilityPolicy(ctx, name, arn, p, cfg)
		if err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		// The group has to exist before the grant scoped to it means anything:
		// a CreateSchedule into a missing group fails ResourceNotFound, which
		// the tenant sees and nothing else does.
		group, err := r.ensureScheduleGroup(ctx, p, cfg)
		if err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		if err := r.ensureTenantSecretsPolicy(ctx, name, arn, p, cfg); err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		if err := r.ensureTenantKeyPolicy(ctx, name, p, cfg); err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		binding, err := r.ensureTenantPodIdentity(ctx, p, cfg, arn)
		if err != nil {
			return iamReconcileResult{RoleARN: arn}, err
		}
		gwBinding, err := r.ensureGatewayPodIdentity(ctx, p, cfg, arn)
		if err != nil {
			return iamReconcileResult{RoleARN: arn, PodIdentity: binding}, err
		}
		return iamReconcileResult{RoleARN: arn, PodIdentity: binding, GatewayPodIdentity: gwBinding, UngrantedCapabilities: ungranted, ScheduleGroup: group}, nil
	}
	if !isIAMNotFound(getErr) {
		return iamReconcileResult{}, fmt.Errorf("iam GetRole: %w", getErr)
	}

	createInput := &iam.CreateRoleInput{
		RoleName:                 aws.String(name),
		Path:                     aws.String(cfg.tenantPath()),
		AssumeRolePolicyDocument: aws.String(trust),
		Description:              aws.String(fmt.Sprintf("Tenant role for Platform %s (tenant %s)", p.Name, p.Spec.Tenant)),
		Tags:                     tenantRoleTags(p, cfg),
	}
	if cfg.TenantPermissionsBoundaryARN != "" {
		createInput.PermissionsBoundary = aws.String(cfg.TenantPermissionsBoundaryARN)
	}
	createOut, err := r.IAM.CreateRole(ctx, createInput)
	if err != nil {
		return iamReconcileResult{}, fmt.Errorf("iam CreateRole %s: %w", name, err)
	}
	arn := aws.ToString(createOut.Role.Arn)

	// Fresh role can't be suspended yet — go straight to attach.
	if err := r.reconcileManagedPolicies(ctx, name, cfg.TenantBaselinePolicyARN, p.Spec.Identity.ExtraPolicyArns); err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	if err := r.ensureModelScopingPolicy(ctx, name, arn, p.Spec.Identity, cfg); err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	if err := r.ensureDatastorePolicy(ctx, name, arn, p, cfg); err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	ungranted, err := r.ensureCapabilityPolicy(ctx, name, arn, p, cfg)
	if err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	group, err := r.ensureScheduleGroup(ctx, p, cfg)
	if err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	if err := r.ensureTenantSecretsPolicy(ctx, name, arn, p, cfg); err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	if err := r.ensureTenantKeyPolicy(ctx, name, p, cfg); err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	binding, err := r.ensureTenantPodIdentity(ctx, p, cfg, arn)
	if err != nil {
		return iamReconcileResult{RoleARN: arn}, err
	}
	gwBinding, err := r.ensureGatewayPodIdentity(ctx, p, cfg, arn)
	if err != nil {
		return iamReconcileResult{RoleARN: arn, PodIdentity: binding}, err
	}
	return iamReconcileResult{RoleARN: arn, PodIdentity: binding, GatewayPodIdentity: gwBinding, UngrantedCapabilities: ungranted, ScheduleGroup: group}, nil
}

// ensureTenantPodIdentity binds the Platform's IAM role to the ServiceAccount
// the tenant's pods actually run under, resolving the correct host name per
// isolation tier:
//
//   - namespace tier: the host tenant-runtime SA, targeted directly.
//   - vcluster tier: the SYNCED host ServiceAccount vcluster's syncer minted from
//     the virtual tenant-runtime SA. Its host (namespace, serviceAccountName) is
//     what EKS Pod Identity matches — the virtual "tenant-runtime" name would
//     match no host pod. discoverSyncedHostSA returns errVClusterNotReady until
//     the syncer has materialized it; reconcileVClusterTier gates on that before
//     IAM runs, so by here the discovery succeeds and cross-checks the name.
//
// The IAM role name and the association's other arguments are identical across
// tiers; only the serviceAccount argument moves. No new AWS primitive is needed.
//
// Returns the binding it reconciled so the reconciler can publish it on
// status.podIdentity. Nil when there is no EKS client — nothing was bound, so
// there is nothing to report.
func (r *PlatformReconciler) ensureTenantPodIdentity(
	ctx context.Context, p *platformv1alpha1.Platform, cfg IAMConfig, roleARN string,
) (*platformv1alpha1.PodIdentityStatus, error) {
	saName := tenantSAName
	if p.Spec.Isolation == isolationVCluster {
		synced, err := r.discoverSyncedHostSA(ctx, p)
		if err != nil {
			return nil, err
		}
		saName = synced
	}
	ns := PlatformNamespace(p)
	if err := r.ensurePodIdentityAssociation(ctx, cfg, ns, saName, roleARN); err != nil {
		return nil, err
	}
	if r.EKS == nil {
		return nil, nil
	}
	return &platformv1alpha1.PodIdentityStatus{
		ClusterName:    cfg.ClusterName,
		Namespace:      ns,
		ServiceAccount: saName,
		RoleArn:        roleARN,
	}, nil
}

// ensureGatewayPodIdentity binds the ModelGateway's Envoy ServiceAccount to the
// tenant role, so the gateway invokes Bedrock as the tenant: the per-tenant
// model scoping, quota and cost attribution all key on that role's ARN.
//
// It is a second ServiceAccount because Envoy Gateway will not run a gateway
// under the first. In GatewayNamespace deploy mode its infrastructure provider
// applies the proxy's ServiceAccount before anything else and skips the whole
// data plane when a same-named ServiceAccount exists without its own ownership
// labels (checkOwnership in internal/infrastructure/kubernetes/infra_resource.go
// at v1.10.0) — which tenant-runtime always does. Labelling tenant-runtime as
// gateway-owned would get past the check and hand the account to Envoy
// Gateway: it server-side applies its own labels, an owner reference to the
// Gateway and automountServiceAccountToken: false onto it, and deletes it with
// the Gateway (deleteServiceAccount, and garbage collection through that owner
// reference), taking every tenant workload's identity with it. So Envoy Gateway
// owns <platform>-gateway outright, and this association is the only thing the
// operator holds about it.
//
// The name is deterministic and the same on both isolation tiers: the gateway
// runs on the host in the tenant namespace, never inside a vcluster. EKS takes
// an association for a ServiceAccount that does not exist yet, and the
// ModelGateway reconciler waits for the binding this returns to be published
// before it renders the gateway, so no Envoy pod is admitted without it.
func (r *PlatformReconciler) ensureGatewayPodIdentity(
	ctx context.Context, p *platformv1alpha1.Platform, cfg IAMConfig, roleARN string,
) (*platformv1alpha1.PodIdentityStatus, error) {
	ns := PlatformNamespace(p)
	sa := gatewayServiceAccountName(p)
	if err := r.ensurePodIdentityAssociation(ctx, cfg, ns, sa, roleARN); err != nil {
		return nil, fmt.Errorf("gateway ServiceAccount %s/%s: %w", ns, sa, err)
	}
	if r.EKS == nil {
		return nil, nil
	}
	return &platformv1alpha1.PodIdentityStatus{
		ClusterName:    cfg.ClusterName,
		Namespace:      ns,
		ServiceAccount: sa,
		RoleArn:        roleARN,
	}, nil
}

// ensurePodIdentityAssociation binds a ServiceAccount to an IAM role through
// EKS Pod Identity, so pods using the SA receive the role's credentials with no
// role-arn annotation. It converges on that binding and no other: an
// association for the (namespace, serviceAccount) that names another role, or
// chains to a target role, hands those pods credentials the operator did not
// scope, so it is deleted and the binding created in its place. The list
// summary carries no role, so each association listed is described. A pass
// over a converged binding writes nothing. A nil EKS client (envtest / dev
// without AWS) is a silent no-op, mirroring the IAM-nil short-circuit.
func (r *PlatformReconciler) ensurePodIdentityAssociation(ctx context.Context, cfg IAMConfig, namespace, serviceAccount, roleARN string) error {
	if r.EKS == nil {
		return nil
	}
	if cfg.ClusterName == "" {
		return fmt.Errorf("ensurePodIdentityAssociation: ClusterName must be set in IAMConfig")
	}
	listOut, err := r.EKS.ListPodIdentityAssociations(ctx, &eks.ListPodIdentityAssociationsInput{
		ClusterName:    aws.String(cfg.ClusterName),
		Namespace:      aws.String(namespace),
		ServiceAccount: aws.String(serviceAccount),
	})
	if err != nil {
		return fmt.Errorf("eks ListPodIdentityAssociations: %w", err)
	}
	bound := false
	for _, a := range listOut.Associations {
		id := aws.ToString(a.AssociationId)
		desc, err := r.EKS.DescribePodIdentityAssociation(ctx, &eks.DescribePodIdentityAssociationInput{
			ClusterName:   aws.String(cfg.ClusterName),
			AssociationId: a.AssociationId,
		})
		if err != nil {
			return fmt.Errorf("eks DescribePodIdentityAssociation %s: %w", id, err)
		}
		if !bound && bindsExactly(desc.Association, roleARN) {
			bound = true
			continue
		}
		if _, err := r.EKS.DeletePodIdentityAssociation(ctx, &eks.DeletePodIdentityAssociationInput{
			ClusterName:   aws.String(cfg.ClusterName),
			AssociationId: a.AssociationId,
		}); err != nil {
			return fmt.Errorf("eks DeletePodIdentityAssociation %s (bound to %s, not %s): %w",
				id, associationRole(desc.Association), roleARN, err)
		}
	}
	if bound {
		return nil
	}
	if _, err := r.EKS.CreatePodIdentityAssociation(ctx, &eks.CreatePodIdentityAssociationInput{
		ClusterName:    aws.String(cfg.ClusterName),
		Namespace:      aws.String(namespace),
		ServiceAccount: aws.String(serviceAccount),
		RoleArn:        aws.String(roleARN),
	}); err != nil {
		return fmt.Errorf("eks CreatePodIdentityAssociation: %w", err)
	}
	return nil
}

// bindsExactly reports whether an association hands its pods roleARN's own
// credentials: it names that role and chains to no target role, whose
// credentials the pods would receive instead.
func bindsExactly(a *ekstypes.PodIdentityAssociation, roleARN string) bool {
	return a != nil && aws.ToString(a.RoleArn) == roleARN && aws.ToString(a.TargetRoleArn) == ""
}

// associationRole names the role an association hands its pods, for an error
// that says what is being replaced.
func associationRole(a *ekstypes.PodIdentityAssociation) string {
	switch {
	case a == nil:
		return "an undescribed role"
	case aws.ToString(a.TargetRoleArn) != "":
		return aws.ToString(a.RoleArn) + " chaining to " + aws.ToString(a.TargetRoleArn)
	default:
		return aws.ToString(a.RoleArn)
	}
}

// deletePodIdentityAssociation removes the Pod Identity association for
// serviceAccount in namespace, the tenant's or the eval runner's, so the
// binding doesn't outlive its role. It runs from the finalizer and from a pass
// that retires an eval account from a namespace it moved out of, and tolerates
// a nil EKS client and a missing association so either can repeat safely.
func (r *PlatformReconciler) deletePodIdentityAssociation(ctx context.Context, cfg IAMConfig, namespace, serviceAccount string) error {
	if r.EKS == nil || cfg.ClusterName == "" {
		return nil
	}
	listOut, err := r.EKS.ListPodIdentityAssociations(ctx, &eks.ListPodIdentityAssociationsInput{
		ClusterName:    aws.String(cfg.ClusterName),
		Namespace:      aws.String(namespace),
		ServiceAccount: aws.String(serviceAccount),
	})
	if err != nil {
		return fmt.Errorf("eks ListPodIdentityAssociations: %w", err)
	}
	for _, a := range listOut.Associations {
		if _, err := r.EKS.DeletePodIdentityAssociation(ctx, &eks.DeletePodIdentityAssociationInput{
			ClusterName:   aws.String(cfg.ClusterName),
			AssociationId: a.AssociationId,
		}); err != nil {
			return fmt.Errorf("eks DeletePodIdentityAssociation: %w", err)
		}
	}
	return nil
}

// reconcileManagedPolicies makes the set of attached managed policies on
// the tenant role match {baselineARN} ∪ extraPolicyArns. Idempotent: lists
// what's attached, attaches anything in the desired set that's missing.
// Does NOT detach attachments that aren't in the desired set — IAM has no
// per-attachment tag to mark "operator-owned", so blind detachment would
// fight any external policy the operator team attaches out-of-band.
// Spec-driven cleanup of removed ExtraPolicyArns is tracked separately.
//
// Paginates the list so roles approaching IAM's attach-policy soft-limit
// (≈20 by default, raisable to 50) still scan their full attachment set.
func (r *PlatformReconciler) reconcileManagedPolicies(ctx context.Context, roleName, baselineARN string, extraPolicyArns []string) error {
	desired := make(map[string]struct{}, 1+len(extraPolicyArns))
	if baselineARN != "" {
		desired[baselineARN] = struct{}{}
	}
	for _, arn := range extraPolicyArns {
		if arn != "" {
			desired[arn] = struct{}{}
		}
	}
	if len(desired) == 0 {
		return nil // dev/test mode with neither baseline nor extras configured
	}

	attached := make(map[string]struct{}, len(desired))
	var marker *string
	for {
		listOut, err := r.IAM.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{
			RoleName: aws.String(roleName),
			Marker:   marker,
		})
		if err != nil {
			return fmt.Errorf("iam ListAttachedRolePolicies: %w", err)
		}
		for _, p := range listOut.AttachedPolicies {
			attached[aws.ToString(p.PolicyArn)] = struct{}{}
		}
		if !listOut.IsTruncated || listOut.Marker == nil {
			break
		}
		marker = listOut.Marker
	}

	for arn := range desired {
		if _, ok := attached[arn]; ok {
			continue
		}
		if _, err := r.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
			RoleName:  aws.String(roleName),
			PolicyArn: aws.String(arn),
		}); err != nil {
			return fmt.Errorf("iam AttachRolePolicy %s: %w", arn, err)
		}
	}
	return nil
}

// deleteIamRole is the finalizer counterpart: remove the Pod Identity
// associations (tenant-runtime's and the gateway's), detach all policies, and
// delete the tenant role. Tolerates a missing association and NotFound so
// re-runs are safe.
func (r *PlatformReconciler) deleteIamRole(ctx context.Context, p *platformv1alpha1.Platform, cfg IAMConfig) error {
	if err := r.deletePodIdentityAssociation(ctx, cfg, PlatformNamespace(p), tenantSAName); err != nil {
		return err
	}
	if err := r.deletePodIdentityAssociation(ctx, cfg, PlatformNamespace(p), gatewayServiceAccountName(p)); err != nil {
		return err
	}
	// The scheduler-invoke role is operator-owned (unlike a datastore), so the
	// finalizer removes it. No-op when the Platform never declared the capability.
	if err := r.deleteSchedulerInvokeRole(ctx, p, cfg); err != nil {
		return err
	}
	return r.detachAndDeleteRole(ctx, tenantRoleName(cfg.ClusterName, p))
}

// detachAndDeleteRole detaches every managed policy from a role, deletes its
// inline policies (IAM refuses DeleteRole while the bedrock-model-scoping
// policy remains), and deletes it. Every deletion of a role the operator mints
// goes through it. Tolerates NotFound at every step so re-runs (and roles that
// were never created) are safe no-ops.
func (r *PlatformReconciler) detachAndDeleteRole(ctx context.Context, name string) error {
	if r.IAM == nil {
		return nil
	}
	var marker *string
	for {
		listOut, err := r.IAM.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{
			RoleName: aws.String(name),
			Marker:   marker,
		})
		if isIAMNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("iam ListAttachedRolePolicies: %w", err)
		}
		for _, ap := range listOut.AttachedPolicies {
			if _, err := r.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{
				RoleName:  aws.String(name),
				PolicyArn: ap.PolicyArn,
			}); err != nil && !isIAMNotFound(err) {
				return fmt.Errorf("iam DetachRolePolicy: %w", err)
			}
		}
		if !listOut.IsTruncated || listOut.Marker == nil {
			break
		}
		marker = listOut.Marker
	}
	if err := r.deleteInlinePolicies(ctx, name); err != nil {
		return err
	}
	if _, err := r.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(name)}); err != nil && !isIAMNotFound(err) {
		return fmt.Errorf("iam DeleteRole: %w", err)
	}
	return nil
}

// isIAMAccessDenied reports IAM refusing a call. For a call naming a role,
// that is also IAM's answer for a name no role holds when the caller's grants
// do not reach the name's root-path ARN (see ensureEvalRole).
func isIAMAccessDenied(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "AccessDenied"
}

// isIAMNotFound returns true for IAM's NoSuchEntityException.
func isIAMNotFound(err error) bool {
	if err == nil {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "NoSuchEntity"
	}
	return false
}
