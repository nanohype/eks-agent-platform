/*
Copyright 2026 stxkxs.

Licensed under the Apache License, Version 2.0 (the "License");
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlruntime "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	governancev1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/governance/v1alpha1"
	platformv1alpha1 "github.com/nanohype/eks-agent-platform/operators/api/platform/v1alpha1"
	"github.com/nanohype/eks-agent-platform/operators/internal/awsclients"
)

// PlatformReconciler reconciles Platform CRs. It owns:
//   - the per-Platform tenant Namespace (with Pod Security Standards label),
//   - ResourceQuota + LimitRange + default-deny NetworkPolicy in that ns,
//   - the ArgoCD AppProject scoped to that namespace + Platform source repos,
//   - the per-Platform tenant IAM role (baseline attachment + the
//     bedrock-model-scoping inline policy reconciled from spec.identity),
//     and the per-tenant S3 bucket-policy statement,
//   - the per-Platform eval identity: a ServiceAccount in the eval runtime
//     namespace bound to a role scoped to the Platform's own eval-reports
//     prefixes (platform_eval_identity.go).
//
// The k8s-side reconciliation runs first and unconditionally; AWS-side
// state is reconciled behind interface-injected clients (IAM/S3) that
// can be nil in tests, so the reconciler stays unit-testable.
type PlatformReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Concurrency int

	// Recorder emits Warning events for conditions an operator needs to see
	// without reading the CR — currently a declared capability that resolved to
	// no grant. Nil in unit-test paths that construct the reconciler directly;
	// every use goes through recordWarning, which no-ops on nil rather than
	// making the recorder a construction requirement for tests that do not
	// exercise this path.
	//
	// events.EventRecorder rather than record.EventRecorder: controller-runtime
	// marks the older provider obsolete in favour of the events/v1 API, and its
	// signature carries `related` and `action` as fields alongside the note,
	// where the older one folded them into the message.
	Recorder events.EventRecorder

	// NetworkEngine ("cilium"|"kubernetes") selects whether tenant egress is a
	// CiliumNetworkPolicy (required to allow the host-entity Pod Identity creds
	// endpoint) or a vanilla NetworkPolicy. Wired by main.go from the chart.
	NetworkEngine string

	// TenantMetricsScrapers are the pods each Platform namespace's tenant-ingress
	// policy admits to scrape its workloads. Wired by main.go from
	// --tenant-metrics-scrapers, which the chart renders from
	// networkPolicy.tenantMetricsScrapers and main.go refuses when empty. Left
	// empty here, as in unit-test paths that construct the reconciler directly,
	// the policy carries no scrape rule rather than one with no source, which
	// would admit every source.
	TenantMetricsScrapers []MetricsScraper

	// APIReader reads the impersonate grant past the manager's cache, which can
	// trail the operator's own last write (platform_rbac.go). It is also what the
	// Platform's sync RoleBinding is read through, rather than that cache
	// (ensureTenantSyncIdentity), so the operator runs no cluster-wide
	// RoleBinding informer, and a binding it has just deleted is never read back
	// from the cache. It reads Argo CD's sync impersonation switch the same way
	// (argoCDImpersonates). SetupWithManager sets it to the manager's API reader
	// when it is unset; with none set, Client is read.
	APIReader client.Reader

	// AWS — wired by main.go from operatorconfig + awsclients. May be nil
	// in unit-test paths that exercise only k8s-side reconciliation.
	IAM awsclients.IAM
	EKS awsclients.EKS
	S3  awsclients.S3
	// Scheduler creates the per-tenant EventBridge Scheduler group a
	// Platform declaring eventBridgeScheduler owns. Nil where the capability
	// is unused or AWS is not wired; ensureScheduleGroup no-ops rather than
	// failing, matching every other client on this struct.
	Scheduler awsclients.Scheduler
	// SSM resolves the per-tenant master-secret ARNs the tenant-substrate
	// component publishes. Read per reconcile rather than at startup: a tenant's
	// Aurora cluster can be created after the operator boots, and a stale
	// snapshot would leave that tenant with no database grant until a restart.
	SSM awsclients.SSM

	// IAMCfg carries the SSM-resolved values the IAM step needs:
	// TenantIAMPath, TenantBaselinePolicyARN, ClusterName, Environment.
	IAMCfg IAMConfig
	// AWSCfg carries the SSM-resolved values the S3 step needs:
	// ArtifactsBucketName, Environment.
	AWSCfg PlatformAWSConfig
	// Eval locates the eval runtime each Platform's eval identity is minted
	// into. The zero value (no reports bucket) mints no eval identity; the
	// finalizer still removes one a Platform records (deleteEvalIdentity).
	Eval EvalIdentityConfig

	// VCluster builds the per-Platform virtual-cluster client for the vcluster
	// isolation tier. nil in the namespace tier and in k8s-only test paths; the
	// vcluster tier fails closed when it's nil (never silently downgrades). See
	// docs/adr/0008-vcluster-isolation-tier.md.
	VCluster VClusterClientFactory
	// VClusterCfg pins the vcluster chart coordinates + in-vcluster init-charts.
	VClusterCfg VClusterConfig

	// bucketPolicyMu serializes the read-modify-write of the SHARED artifacts
	// bucket policy across concurrent reconciles. That policy is one document
	// holding a statement per tenant; with MaxConcurrentReconciles > 1 two
	// Platform reconciles could otherwise interleave Get→mutate→Put and
	// silently drop a peer tenant's statement. The operator runs as a single
	// leader (leader election), so a process-local mutex is sufficient.
	bucketPolicyMu sync.Mutex
}

// +kubebuilder:rbac:groups=platform.nanohype.dev,resources=platforms,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=platform.nanohype.dev,resources=platforms/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.nanohype.dev,resources=platforms/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces;resourcequotas;limitranges,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cilium.io,resources=ciliumnetworkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=argoproj.io,resources=appprojects;applications,verbs=get;list;watch;create;update;patch;delete
// The AppProject's deny sync windows are rendered from SLOPolicy hold state, so
// this reconciler reads that kind. Read-only — the SLO reconciler owns its own
// status and this one never writes it.
// +kubebuilder:rbac:groups=governance.nanohype.dev,resources=slopolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
// The Platform's sync RoleBindings, argocd-sync on the namespace tier and
// argocd-vcluster-sync on the vcluster tier, are the only RoleBindings the
// operator writes, so
// reading, replacing and deleting are held to their names. Creating cannot be:
// Kubernetes authorizes a create before the object has a name to match.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=create
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;update;delete,resourceNames=argocd-sync;argocd-vcluster-sync
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=eks-agent-platform-tenant-sync;eks-agent-platform-vcluster-sync
// +kubebuilder:rbac:groups="",resources=users,verbs=impersonate
// vcluster tier: read the vcluster kubeconfig Secret + write the ArgoCD cluster-
// registration Secret; discover the syncer-created host ServiceAccount + drain-
// check synced Pods; create the tenant ServiceAccount on the host tier.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// vcluster tier: read whether Argo CD's sync impersonation is on
// (argoCDImpersonates).
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get,resourceNames=argocd-cm
// The finalizer suspends the Platform's eval schedules before it deletes the
// eval ServiceAccount they run under (suspendEvalSchedules).
// +kubebuilder:rbac:groups=argoproj.io,resources=cronworkflows,verbs=list;patch

// Reconcile drives a Platform CR toward its desired state.
func (r *PlatformReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// One record of the roles' inline policies for this pass, so each role is
	// listed at most once however many of its inline policies the pass looks up
	// (inlinePolicyHoldings).
	ctx = withInlinePolicyHoldings(ctx)
	logger := log.FromContext(ctx).WithValues("platform", req.NamespacedName)

	platform, err := r.fetchPlatform(ctx, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if platform == nil {
		// Deleted while we were queued; nothing to do.
		return ctrl.Result{}, nil
	}

	// Finalizer-driven cleanup. When DeletionTimestamp is set we tear down
	// the tenant namespace + AppProject + IAM role (resources the kube GC
	// can't reap via OwnerReferences from a namespaced parent), then drop
	// the finalizer.
	//
	// Datastores are deliberately NOT touched here: the tenant-substrate module
	// owns them, and the operator holds no delete permission on any datastore
	// service (the T1 guarantee is enforced by permission, not finalizer logic).
	// So `kubectl delete platform` orphans the datastores intact — each still
	// carrying the module-set Tenant tag recording what owned it — and this
	// finalizer only releases the operator's own resources. Nothing here can
	// wedge on a datastore, which is the point.
	if !platform.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(platform, finalizerName) {
			// The grant to impersonate people goes first. No step below needs it,
			// and each can hold the ones after it: the vcluster's teardown waits
			// for it to drain, and an AWS call can go on failing. A revocation that
			// fails holds none of them in turn, only the finalizer. A no-op when
			// attribution was never enabled.
			revokeErr := r.deleteOperatorImpersonateRBAC(ctx, platform)
			if revokeErr != nil {
				logger.Error(revokeErr, "impersonate RBAC cleanup failed; will retry")
			}
			// vcluster tier: tear the virtual cluster down next (reverse of
			// provisioning) and gate the finalizer on it being fully drained, so a
			// deleted Platform can orphan neither the vcluster nor the host objects
			// its syncer created (nor the synced-SA Pod Identity association on the
			// AWS side, which a namespace delete alone will not reap).
			if platform.Spec.Isolation == isolationVCluster {
				if err := r.cleanupVClusterResources(ctx, platform, r.IAMCfg); err != nil {
					logger.Error(err, "vcluster cleanup incomplete; will retry")
					return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
				}
			}
			if err := r.cleanupTenantResources(ctx, platform); err != nil {
				logger.Error(err, "k8s cleanup failed; will retry")
				return ctrl.Result{}, err
			}
			if err := r.removeBucketPolicyStatements(ctx, platform, r.AWSCfg); err != nil {
				logger.Error(err, "bucket policy cleanup failed; will retry")
				return ctrl.Result{}, err
			}
			if err := r.deleteIamRole(ctx, platform, r.IAMCfg); err != nil {
				logger.Error(err, "IAM role cleanup failed; will retry")
				return ctrl.Result{}, err
			}
			// A no-op when attribution was never enabled.
			if err := r.deleteSessionRole(ctx, platform, r.IAMCfg.ClusterName); err != nil {
				logger.Error(err, "session role cleanup failed; will retry")
				return ctrl.Result{}, err
			}
			if err := r.deleteEvalIdentity(ctx, platform); err != nil {
				logger.Error(err, "eval identity cleanup failed; will retry")
				return ctrl.Result{}, err
			}
			if revokeErr != nil {
				return ctrl.Result{}, revokeErr
			}
			controllerutil.RemoveFinalizer(platform, finalizerName)
			if err := r.Update(ctx, platform); err != nil {
				return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
			}
		}
		forgetPlatformSeries(platform.Namespace, platform.Name)
		return ctrl.Result{}, nil
	}

	// Ensure finalizer is present before doing any provisioning so we never
	// orphan AWS state on a fast-create-then-delete.
	if !controllerutil.ContainsFinalizer(platform, finalizerName) {
		controllerutil.AddFinalizer(platform, finalizerName)
		if err := r.Update(ctx, platform); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
		return ctrl.Result{RequeueAfter: time.Millisecond * 100}, nil
	}

	// Mark Provisioning at the start of a generation transition. A Suspended or Failed
	// Platform keeps that phase until a pass finds otherwise: an edit neither lifts the
	// kill-switch nor installs Argo CD. Such a pass can end with the generation still
	// unobserved, and each write of the status starts the next one, so a phase that
	// went to Provisioning and back would keep the operator going round.
	if platform.Status.ObservedGeneration != platform.Generation &&
		platform.Status.Phase != phaseSuspended && platform.Status.Phase != phaseFailed {
		platform.Status.Phase = phaseProvisioning
		if err := r.Status().Update(ctx, platform); err != nil {
			logger.Error(err, "status update to Provisioning")
		}
	}

	// Whoever spec.attribution no longer names comes off the impersonate grant
	// before any step runs: a step that fails ends the pass, and would leave them
	// impersonable for as long as it failed. A withdrawal that fails holds up no
	// step in turn. Each pass tries it again, and the status does not report the
	// edit as observed until it goes through. A pass that runs every step returns
	// the error; one that waits on the vcluster tier comes round on that tier's
	// interval.
	withdrawErr := r.withdrawOperatorImpersonateRBAC(ctx, platform)
	if withdrawErr != nil {
		logger.Error(withdrawErr, "withdrawOperatorImpersonateRBAC failed; will retry")
	}

	// k8s-side reconcile. Ordered: namespace must exist before
	// quota/limits/networkpolicy can land in it.
	steps := []struct {
		name string
		fn   func(context.Context, *platformv1alpha1.Platform) error
	}{
		{"ensureNamespace", r.ensureNamespace},
		{"ensureQuota", r.ensureQuota},
		{"ensureLimitRange", r.ensureLimitRange},
		{"ensureNetworkPolicy", r.ensureNetworkPolicy},
		{"ensureTenantIngressPolicy", r.ensureTenantIngressPolicy},
		{"ensureTenantCiliumEgress", r.ensureTenantCiliumEgress},
		{"ensureGatewayEgressPolicy", r.ensureGatewayEgressPolicy},
		{"ensureGatewayCiliumEgress", r.ensureGatewayCiliumEgress},
		{"ensureTenantSyncIdentity", r.ensureTenantSyncIdentity},
		{"ensureAppProject", r.ensureAppProject},
	}
	stored := slices.Clone(platform.Status.Conditions)
	// Cluster-scoped kinds the project should no longer admit are taken back before
	// any step runs. The project's own step comes last, since the project lets a
	// tenant's Application into the namespace the others close in, and one of them
	// failing ends the pass before it. A withdrawal that fails holds up no step in
	// turn: ensureAppProject settles the list, or fails the pass itself.
	if err := r.withdrawTenantClusterScopedKinds(ctx, platform); err != nil {
		logger.Error(err, "withdrawTenantClusterScopedKinds failed; will retry")
	}
	for _, s := range steps {
		if err := s.fn(ctx, platform); err != nil {
			// AppProject CRD may not be installed on every cluster; tolerate.
			if s.name == "ensureAppProject" && isNoKindMatch(err) {
				logger.Info("AppProject CRD not installed; skipping (ArgoCD not on this cluster)")
				continue
			}
			logger.Error(err, "reconcile step failed", "step", s.name)
			return ctrl.Result{}, err
		}
	}
	// What the project admits goes on status here. A later step that fails ends the
	// pass before its status write, and the ClusterScopedKindsAdmitted condition
	// would go on describing the project as an earlier pass left it. A refusal holds
	// up no step below, which may have access of its own to withdraw. The pass's last
	// status write carries the condition too, and fails the pass if it is refused.
	if err := r.storeConditions(ctx, platform, stored); err != nil {
		logger.Error(err, "storeConditions failed; will retry")
	}

	// vcluster isolation tier: layer the per-Platform virtual cluster on top of
	// the host-side provisioning above (which stays intact and load-bearing as the
	// containment layer). Fails closed and requeues while converging, so the IAM
	// binding below targets the syncer-created host ServiceAccount only once it
	// actually exists. See docs/adr/0008-vcluster-isolation-tier.md.
	if platform.Spec.Isolation == isolationVCluster {
		ready, verr := r.reconcileVClusterTier(ctx, platform)
		switch {
		case errors.Is(verr, errArgoCDRequired):
			logger.Error(verr, "vcluster tier requires ArgoCD; failing closed (no downgrade to namespace isolation)")
			platform.Status.Phase = phaseFailed
			setVClusterReady(platform, metav1.ConditionFalse, "ArgoCDRequired",
				"isolation: vcluster requires ArgoCD; AppProject/Application CRDs are not installed on this cluster")
			if serr := r.Status().Update(ctx, platform); serr != nil {
				return ctrl.Result{}, serr
			}
			return ctrl.Result{RequeueAfter: 60 * time.Second}, nil
		case verr != nil:
			logger.Error(verr, "vcluster tier reconcile failed")
			setVClusterReady(platform, metav1.ConditionFalse, "VClusterError", verr.Error())
			if serr := r.Status().Update(ctx, platform); serr != nil {
				logger.Error(serr, "status update after vcluster error")
			}
			return ctrl.Result{}, verr
		case !ready:
			logger.Info("vcluster tier converging; requeueing")
			platform.Status.Phase = phaseProvisioning
			setVClusterReady(platform, metav1.ConditionFalse, "Provisioning",
				"virtual cluster installing; waiting on kubeconfig and the synced tenant ServiceAccount")
			if serr := r.Status().Update(ctx, platform); serr != nil {
				return ctrl.Result{}, serr
			}
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
		// ready — VClusterReady=True is set in the Ready status block below.
	}

	// AWS-side: tenant role. If r.IAM is nil (unit-test path), the
	// helper returns ({}, nil) and we leave status.IamRoleArn empty.
	susp, err := r.ensureIamRole(ctx, platform, r.IAMCfg)
	if err != nil {
		logger.Error(err, "ensureIamRole failed")
		return ctrl.Result{}, err
	}
	// A suspension goes on status as soon as the tag is read. A step that fails below
	// ends the pass before its status write, and the Platform's fleets, sandbox pools
	// and sessions stop only once it is Suspended.
	if susp.Suspended && platform.Status.Phase != phaseSuspended {
		markSuspended(platform, susp)
		if err := r.Status().Update(ctx, platform); err != nil {
			logger.Error(err, "status update to Suspended")
		}
	}

	// AWS-side: the tenant's S3 bucket-policy statement, which is the whole
	// boundary between one tenant's objects and another's. Skipped when
	// suspended — the tenant role has had its baseline detached and must not
	// regain artifact access while the kill-switch is in effect.
	if !susp.Suspended {
		if err := r.ensureBucketPolicy(ctx, platform, susp.RoleARN, r.AWSCfg); err != nil {
			logger.Error(err, "ensureBucketPolicy failed")
			return ctrl.Result{}, err
		}
	}

	// The identity the Platform's eval runs hold. Not gated on suspension: the
	// eval role carries no model access for the kill-switch to withdraw. Its
	// outcome goes on the EvalIdentityReady condition rather than into the
	// reconcile's result, so a failure here neither holds the Platform's own
	// phase nor drops this pass's status write; the periodic requeue every
	// IAM-wired pass ends with retries it.
	evalOutcome, evalErr := r.ensureEvalIdentity(ctx, platform)
	r.reportEvalIdentity(ctx, platform, evalOutcome, evalErr)

	// Update status. status.phase = Suspended when the kill-switch tag is
	// set; otherwise Ready.
	platform.Status.Namespace = PlatformNamespace(platform)
	// Only overwrite IamRoleArn when the IAM client returned one. The
	// envtest / no-IAM path returns empty string; preserve any value
	// previously written by a prior reconcile rather than clobbering.
	if susp.RoleARN != "" {
		platform.Status.IamRoleArn = susp.RoleARN
		// The configured boundary, not the role's own, which would match itself.
		platform.Status.PermissionsBoundaryArn = r.IAMCfg.TenantPermissionsBoundaryARN
	}
	// Same rule for the Pod Identity binding: nil means this pass reconciled no
	// association (no EKS client, or the suspended short-circuit returned before
	// any AWS write), not that the binding is gone.
	if susp.PodIdentity != nil {
		platform.Status.PodIdentity = susp.PodIdentity
	}
	if susp.GatewayPodIdentity != nil {
		platform.Status.GatewayPodIdentity = susp.GatewayPodIdentity
	}
	platform.Status.ObservedGeneration = platform.Generation

	// Create the tenant-runtime ServiceAccount (no role-arn annotation — its IAM
	// role is bound by the Pod Identity association ensureIamRole created). It is a
	// Platform-level identity primitive: the association targets exactly
	// system:serviceaccount:<ns>:tenant-runtime, so the
	// SA must exist whenever the Platform is Ready — independent of whether the
	// tenant has an AgentFleet yet. The AgentFleet/AgentSandbox reconcilers also
	// ensure it; CreateOrUpdate is idempotent so the duplicate call is harmless.
	//
	// vcluster tier: the tenant SA lives INSIDE the virtual cluster (created by
	// reconcileVClusterTier's bootstrap, then synced to the host under a
	// translated name that the Pod Identity association targets). It is not
	// created directly on the host — doing so would leave an unbound host
	// tenant-runtime SA that no synced pod runs under.
	if platform.Spec.Isolation != isolationVCluster {
		if err := ensureTenantServiceAccount(ctx, r.Client, platform); err != nil {
			logger.Error(err, "ensureTenantServiceAccount failed")
			return ctrl.Result{}, err
		}
	}

	// Per-session human attribution (optional). Provision the session role
	// (assumable by the tenant role with the operator as STS
	// SourceIdentity) + the apiserver impersonate RBAC. Reconciles in both
	// directions: removing spec.attribution tears the pair back down, the RBAC at
	// the start of the pass and the role here. The session role honors the
	// kill-switch via the susp.Suspended flag (baseline detached when suspended,
	// like the tenant role).
	if platform.Spec.Attribution != nil {
		if susp.RoleARN != "" {
			sessionARN, err := r.ensureSessionRole(ctx, platform, susp.RoleARN, susp.Suspended, r.IAMCfg)
			if err != nil {
				logger.Error(err, "ensureSessionRole failed")
				return ctrl.Result{}, err
			}
			if sessionARN != "" {
				platform.Status.SessionRoleArn = sessionARN
			}
		}
		if err := r.ensureOperatorImpersonateRBAC(ctx, platform); err != nil {
			logger.Error(err, "ensureOperatorImpersonateRBAC failed")
			return ctrl.Result{}, err
		}
	} else if platform.Status.SessionRoleArn != "" {
		if err := r.deleteSessionRole(ctx, platform, r.IAMCfg.ClusterName); err != nil {
			logger.Error(err, "deleteSessionRole (attribution removed) failed")
			return ctrl.Result{}, err
		}
		platform.Status.SessionRoleArn = ""
	}
	if withdrawErr != nil {
		return ctrl.Result{}, withdrawErr
	}

	if susp.Suspended {
		markSuspended(platform, susp)
	} else {
		platform.Status.Phase = phaseReady
		platform.Status.SuspendedAt = nil
		platform.Status.SuspendedReason = ""
		// Surface the reconciled Bedrock model boundary. Only written when the
		// IAM client is wired — otherwise no bedrock-model-scoping policy
		// exists on any role and the condition would overclaim.
		if r.IAM != nil {
			upsertCondition(&platform.Status.Conditions, metav1.Condition{
				Type:               "ModelAccessScoped",
				Status:             metav1.ConditionTrue,
				Reason:             modelScopeConditionReason(platform.Spec.Identity),
				Message:            modelScopeConditionMessage(platform.Spec.Identity),
				LastTransitionTime: metav1.Now(),
				ObservedGeneration: platform.Generation,
			})
		}
		// Report declared capabilities that granted nothing. Written only when the
		// IAM client is wired, for the same reason as ModelAccessScoped: with no
		// capability policy built on any role, "all granted" would overclaim.
		//
		// This is the difference between a Platform that is Ready and a Platform
		// whose declarations are all in force. Phase stays Ready — the reconcile
		// succeeded and the policy is correct for the substrate that exists — but
		// an operator who asked for a capability and silently did not get it can
		// now see that from the CR instead of from a tenant's failing workload.
		if r.IAM != nil {
			upsertCondition(&platform.Status.Conditions, capabilitiesGrantedCondition(platform, susp.UngrantedCapabilities))
			// The condition is the durable record; the event is what reaches an
			// operator who runs `kubectl describe` after their agent fails, or a
			// watcher that never reads the CR. Emitted every reconcile while the
			// state holds — the event recorder aggregates repeats rather than
			// flooding, and going quiet after the first would hide it from anyone
			// who arrived later.
			if len(susp.UngrantedCapabilities) > 0 {
				names := make([]string, 0, len(susp.UngrantedCapabilities))
				for _, c := range susp.UngrantedCapabilities {
					names = append(names, string(c))
				}
				r.recordWarning(platform, "CapabilityNotGranted", "ReconcileCapabilityPolicy",
					"declared but granted nothing: %s — the tenant role carries no permission for it; "+
						"the substrate binding it depends on does not exist",
					strings.Join(names, ", "))
			}
		}
		// The schedule group's tags, reported rather than failing the IAM step.
		// The periodic requeue every IAM-wired pass ends with retries a failure.
		r.reportScheduleGroup(ctx, platform, susp.ScheduleGroup)
		upsertCondition(&platform.Status.Conditions, metav1.Condition{
			Type:               "NamespaceReady",
			Status:             metav1.ConditionTrue,
			Reason:             "Provisioned",
			Message:            "tenant namespace and quota/limits/networkpolicy installed",
			LastTransitionTime: metav1.Now(),
			ObservedGeneration: platform.Generation,
		})
		// vcluster tier reached Ready ⇒ the virtual cluster is up, the tenant SA
		// has synced to the host, and Pod Identity binds the synced name.
		if platform.Spec.Isolation == isolationVCluster {
			setVClusterReady(platform, metav1.ConditionTrue, "Provisioned",
				"virtual cluster installed; tenant ServiceAccount synced and bound via Pod Identity")
		}
		upsertCondition(&platform.Status.Conditions, suspendedCondition(platform, r.IAM != nil, susp))
	}
	// Report the declared datastores' resolved identity (ARN + deterministic
	// endpoint) so consumers read one predictable place instead of hand-wiring it
	// per app. Deterministic from the naming convention — no AWS call — and
	// re-derived every reconcile (idempotent). Per-datastore Phase mirrors the
	// Platform phase; a still-provisioning datastore never gated the top-level
	// Ready set above (namespace + identity).
	// Resolved here as well as in the IAM path: the two run in different call
	// chains and the grant must not depend on status having been written first.
	// One GetParameter per relational datastore, and most tenants declare one.
	statusSecretARNs, _, err := r.resolveRelationalSecretARNs(ctx, platform, r.IAMCfg.ClusterName)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolve relational secret ARNs: %w", err)
	}
	platform.Status.Datastores = datastoreStatuses(platform, r.IAMCfg.Environment,
		arnScopeFromRole(susp.RoleARN, r.IAMCfg.Region), platform.Status.Phase, statusSecretARNs)

	if err := r.Status().Update(ctx, platform); err != nil {
		return ctrl.Result{}, fmt.Errorf("status update: %w", err)
	}
	logger.Info("reconcile complete", "phase", platform.Status.Phase, "namespace", platform.Status.Namespace, "suspended", susp.Suspended)
	// Periodic re-queue so we pick up out-of-band kill-switch tag changes
	// (no Platform CR write to trigger us otherwise). Skip when r.IAM is
	// nil — envtest/dev path has nothing to detect, and the unit-test
	// drivers treat RequeueAfter == 0 as the convergence signal. Jittered so
	// many Platforms created together don't re-poll the IAM ListRoleTags path
	// in lockstep (a synchronized thundering herd against the AWS API).
	if r.IAM != nil {
		return ctrl.Result{RequeueAfter: requeueJitter(60 * time.Second)}, nil
	}
	return ctrl.Result{}, nil
}

// requeueJitter spreads a fixed poll interval across a window so reconcilers
// that would otherwise re-queue on the same cadence (e.g. many Platforms
// admitted in one burst) desynchronize their AWS polls. Adds up to +20% to the
// base interval.
func requeueJitter(base time.Duration) time.Duration {
	return wait.Jitter(base, 0.2)
}

// setVClusterReady upserts the VClusterReady condition on a Platform. A single
// helper so every vcluster-tier code path (converging, failed-closed, ready)
// writes the condition the same way — and a PrometheusRule can alert on it.
// suspendedCondition reports the kill-switch tag on the tenant role, including
// that it was not read.
//
// tagRead is what separates the two: ensureIamRole returns a zero result when no
// IAM client is wired, which has the same shape as a role carrying no tag. False
// is a claim that the tag is absent, so a pass that could not look says Unknown
// — the same care the ModelAccessScoped and CapabilitiesGranted conditions take
// on the same branch, for the same reason.
func suspendedCondition(p *platformv1alpha1.Platform, tagRead bool, susp iamReconcileResult) metav1.Condition {
	cond := metav1.Condition{
		Type:               "Suspended",
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: p.Generation,
	}
	switch {
	case !tagRead:
		cond.Status = metav1.ConditionUnknown
		cond.Reason = "SuspensionUnreadable"
		cond.Message = "no IAM client is wired, so the tenant role's kill-switch tag was not read this tick"
	case susp.Suspended:
		cond.Status = metav1.ConditionTrue
		cond.Reason = "KillSwitchActive"
		cond.Message = fmt.Sprintf("tenant role tagged suspended (%s); baseline policy not reattached", susp.Reason)
	default:
		cond.Status = metav1.ConditionFalse
		cond.Reason = "NotSuspended"
		cond.Message = "kill-switch tag not set on the tenant role"
	}
	return cond
}

// markSuspended records on the Platform's status that its tenant role carries the
// kill-switch tag.
func markSuspended(p *platformv1alpha1.Platform, susp iamReconcileResult) {
	p.Status.Phase = phaseSuspended
	if p.Status.SuspendedAt == nil {
		now := metav1.Now()
		p.Status.SuspendedAt = &now
	}
	p.Status.SuspendedReason = susp.Reason
	upsertCondition(&p.Status.Conditions, suspendedCondition(p, true, susp))
}

func setVClusterReady(p *platformv1alpha1.Platform, status metav1.ConditionStatus, reason, message string) {
	upsertCondition(&p.Status.Conditions, metav1.Condition{
		Type:               conditionVClusterReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: p.Generation,
	})
}

// recordWarning emits a Warning event against the Platform, no-oping when no
// recorder is wired. Unit tests construct the reconciler directly and do not all
// need an event sink; making the nil check the helper's job keeps that from
// becoming a construction requirement at every call site.
// action names what the operator was doing, which the events/v1 API carries as
// a field rather than leaving it to be inferred from the note.
func (r *PlatformReconciler) recordWarning(p *platformv1alpha1.Platform, reason, action, noteFmt string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(p, nil, corev1.EventTypeWarning, reason, action, noteFmt, args...)
}

// capabilitiesGrantedCondition reports whether every capability the Platform
// declares is actually in force.
//
// False is not a failure. A capability resolves to no grant when its substrate
// precondition is absent — SES declared with no sending domain bound to the
// tenant is the case this was written for — and the fail-closed resolve that
// produces a narrower policy rather than a broader one is correct. What is
// wrong is doing that silently: without this the Platform reports Ready, the
// grant is absent, and the first symptom is a tenant workload failing with an
// AccessDenied that names nothing about the declaration.
//
// The message names the capabilities rather than counting them, because the
// operator's next question is always which one.
func capabilitiesGrantedCondition(p *platformv1alpha1.Platform, ungranted []platformv1alpha1.Capability) metav1.Condition {
	cond := metav1.Condition{
		Type:               "CapabilitiesGranted",
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: p.Generation,
	}
	switch {
	case len(p.Spec.Identity.Capabilities) == 0:
		cond.Status = metav1.ConditionTrue
		cond.Reason = "NoCapabilitiesDeclared"
		cond.Message = "no capabilities declared"
	case len(ungranted) == 0:
		cond.Status = metav1.ConditionTrue
		cond.Reason = "AllGranted"
		cond.Message = "every declared capability is granted on the tenant role"
	default:
		names := make([]string, 0, len(ungranted))
		for _, c := range ungranted {
			names = append(names, string(c))
		}
		cond.Status = metav1.ConditionFalse
		cond.Reason = "SubstrateBindingMissing"
		cond.Message = fmt.Sprintf(
			"declared but granted nothing: %s — the capability is accepted and the tenant role carries no permission for it; the substrate binding it depends on does not exist",
			strings.Join(names, ", "))
	}
	return cond
}

// upsertCondition adds or replaces a Condition by Type, preserving
// LastTransitionTime when Status hasn't changed (standard k8s pattern). Every
// condition the operator writes goes through here, so here its message is cut
// to fit (boundedConditionMessage): a message carrying another system's text
// would otherwise get the whole status write refused.
func upsertCondition(conditions *[]metav1.Condition, cond metav1.Condition) {
	cond.Message = boundedConditionMessage(cond.Message)
	for i, existing := range *conditions {
		if existing.Type == cond.Type {
			if existing.Status == cond.Status {
				cond.LastTransitionTime = existing.LastTransitionTime
			}
			(*conditions)[i] = cond
			return
		}
	}
	*conditions = append(*conditions, cond)
}

// storeConditions writes the Platform's status when its conditions differ from
// stored, those it carried before the caller set any.
func (r *PlatformReconciler) storeConditions(ctx context.Context, p *platformv1alpha1.Platform, stored []metav1.Condition) error {
	if slices.Equal(p.Status.Conditions, stored) {
		return nil
	}
	if err := r.Status().Update(ctx, p); err != nil {
		return fmt.Errorf("store the Platform's conditions: %w", err)
	}
	return nil
}

// SetupWithManager registers the reconciler with the controller manager.
// Owns() on the namespaced children gives free re-reconcile-on-drift; the
// Namespace itself is cluster-scoped so we can't Own it from a namespaced
// parent — drift on it is handled by the periodic resync.
func (r *PlatformReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := r.Concurrency
	if c <= 0 {
		c = 1
	}
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.Platform{}).
		Owns(&corev1.ResourceQuota{}).
		Owns(&corev1.LimitRange{}).
		Owns(&networkingv1.NetworkPolicy{}).
		// The AppProject's deny sync windows are rendered from SLOPolicy hold
		// state, so a hold engaging or clearing has to re-run this reconciler.
		// Load-bearing rather than an optimization: the periodic resync below is
		// gated on AWS clients being wired, so without this watch the hold would
		// never land at all on a cluster running without them.
		Watches(&governancev1alpha1.SLOPolicy{}, handler.EnqueueRequestsFromMapFunc(sloPolicyToPlatform)).
		Named("platform").
		WithOptions(ctrlruntime.Options{MaxConcurrentReconciles: c}).
		Complete(r)
}

// sloPolicyToPlatform maps an SLOPolicy event to the Platform it references, so
// a hold decision reaches the AppProject writer without waiting for a resync.
func sloPolicyToPlatform(_ context.Context, obj client.Object) []reconcile.Request {
	s, ok := obj.(*governancev1alpha1.SLOPolicy)
	if !ok || s.Spec.PlatformRef.Name == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.PlatformRef.Name},
	}}
}
