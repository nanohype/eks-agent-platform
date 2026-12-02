# ADR 0003 — Threat model + operator IAM blast radius

## Status

Accepted (2026-05-15).

## Context

This platform is a multi-tenant control plane that hands out IAM-backed access to Bedrock. The operator is the _only_ component in the system with `iam:*` permissions, and that scope is what defines the platform's security posture. The trust boundary and assumed adversaries are written down here so reconciler design choices can be evaluated against this contract.

## Decision

This ADR captures (1) the operator's IAM blast radius — what it can do, what it cannot, what happens if it's compromised — and (2) a STRIDE-style threat enumeration with mitigations.

## Operator IAM blast radius

The operator pod assumes the IRSA role provisioned by `landing-zone/components/aws/agent-iam` (`<env>-<cluster>-eks-agent-platform-operator`). The full permission set is the union of policies attached by **three** Terraform components — `agent-iam` owns the role itself plus the IAM/KMS/S3/Bedrock-introspection grants; `cost-access` attaches the Athena/Glue/CloudWatch/CUR policy via `aws_iam_role_policy_attachment.operator_cost` (the pipeline itself is account-scoped in `cost-pipeline`; the grant is per-cluster, so it lives in its per-cluster counterpart); `kill-switch` grants `events:PutEvents` on the breach bus via the bus's resource policy. The "Provisioned in" column below names the component that grants each row.

| Permission                                                                                                                                                                                                               | Scope                                                      | Provisioned in                                                                                                               | Why                                                                                                         | Risk if compromised                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `iam:CreateRole`, `DeleteRole`, `GetRole`, `ListRolePolicies`, `ListAttachedRolePolicies`, `PutRolePolicy`, `DeleteRolePolicy`, `AttachRolePolicy`, `DetachRolePolicy`, `TagRole`, `UntagRole`, `UpdateAssumeRolePolicy` | `arn:aws:iam::<acct>:role/eks-agent-platform/tenants/*`    | `agent-iam` (`aws_iam_role_policy.operator_iam`)                                                                             | Reconcile per-tenant roles                                                                                  | Operator can mint arbitrary roles under that path, attach any policy. **Cannot** mutate roles outside `/eks-agent-platform/tenants/`, so it can't elevate to admin paths.                                                                                                                                                                                                                                                                                                                                                 |
| `iam:CreatePolicy`, `CreatePolicyVersion`, `DeletePolicy`, `DeletePolicyVersion`, `GetPolicy`, `GetPolicyVersion`, `ListPolicyVersions`, `ListEntitiesForPolicy`                                                         | `arn:aws:iam::<acct>:policy/eks-agent-platform/tenants/*`  | `agent-iam` (`aws_iam_role_policy.operator_iam`)                                                                             | Create per-tenant Bedrock-access policies                                                                   | Same blast radius as roles — confined to the IAM path.                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `iam:PassRole`                                                                                                                                                                                                           | Same path, `iam:PassedToService` = `bedrock.amazonaws.com` | `agent-iam` (`aws_iam_role_policy.operator_iam`)                                                                             | Hand tenant roles to Bedrock for cross-region inference profiles                                            | Constrained by the service condition; cannot pass roles to other services.                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `kms:CreateGrant`, `RevokeGrant`, `ListGrants`, `DescribeKey`                                                                                                                                                            | platform data key ARN, `kms:GrantIsForAWSResource = true`  | `agent-iam` (`aws_iam_role_policy.operator_kms`)                                                                             | GRANTED BUT UNUSED — the operator makes no KMS call. The grant is residual on the role rather than a capability the reconciler exercises, and removing it from `agent-iam` costs the platform nothing                                                | Operator can grant decrypt access to its tenant roles. **Cannot** decrypt content directly. The `kms:GrantIsForAWSResource = true` condition forbids freeform grants.                                                                                                                                                                                                                                                                                                                                                     |
| `s3:GetBucketPolicy`, `s3:PutBucketPolicy`, `s3:DeleteBucketPolicy`                                                                                                                                                      | model-artifacts bucket ARN only                            | `agent-iam` (`aws_iam_role_policy.operator`, Sid `ArtifactBucketPolicy`)                                                     | Own the model-artifacts bucket policy (extend per-tenant prefixes; delete when the last Platform finalizes) | Operator owns and rewrites the model-artifacts bucket policy. Mitigation: the bucket blocks all public access and objects are SSE-KMS encrypted by default, so the blast radius is per-tenant S3 access, not bucket exposure; policy changes are CloudTrail-logged. The grant is scoped to model-artifacts only — the eval-reports policy is terraform-owned. In-transit TLS is not policy-enforced on this bucket (unlike eval-reports); a baseline `DenyInsecureTransport` seeded by the operator would close that gap. |
| `bedrock:ListFoundationModels`, `GetFoundationModel`, `ListInferenceProfiles`, `GetInferenceProfile`, `ListGuardrails`, `GetGuardrail`                                                                                   | `*`                                                        | `agent-iam` (`aws_iam_role_policy.operator_bedrock_introspection`)                                                           | Resolve model IDs at reconcile time                                                                         | Read-only introspection. No invocation. No guardrail mutation.                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `events:PutEvents`                                                                                                                                                                                                       | `<env>-<cluster>-killswitch` event bus only                | `kill-switch` (`aws_cloudwatch_event_bus_policy.operator_put` — granted by the bus's resource policy, not the operator role) | Fire BudgetBreach events to trigger the kill-switch state machine                                           | Operator can fire a kill-switch falsely (DoS against itself). The kill-switch state machine is idempotent and recovery is human-only with MFA — false-positive firing is annoying, not destructive. Scope is bus-level: cannot publish to any other EventBridge bus.                                                                                                                                                                                                                                                      |
| `athena:StartQueryExecution`, `GetQueryExecution`, `GetQueryResults`, `StopQueryExecution`, `GetWorkGroup`                                                                                                               | Cost-pipeline Athena workgroup                             | `cost-access` (`aws_iam_role_policy_attachment.operator_cost` → `aws_iam_policy.operator_cost`)                            | Query CUR for per-Platform spend                                                                            | Query-only. No data-modification path.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `glue:GetDatabase`, `GetTable`, `GetTables`, `GetPartitions`                                                                                                                                                             | Cost-pipeline catalog only                                 | `cost-access` (same attachment as above)                                                                                   | Read CUR schema                                                                                             | Read-only.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `s3:GetObject`, `PutObject`, `ListBucket`                                                                                                                                                                                | Athena results bucket                                      | `cost-access` (same attachment)                                                                                            | Athena output staging                                                                                       | Standard query-result pattern; bucket has 30-day TTL.                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `cloudwatch:GetMetricStatistics`, `GetMetricData`, `ListMetrics`                                                                                                                                                         | `*`                                                        | `cost-access` (same attachment)                                                                                            | Bedrock invocation metrics                                                                                  | Read-only.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |

**Operator does not have:**

- `iam:*` outside `/eks-agent-platform/tenants/`
- `kms:Decrypt` or `kms:GenerateDataKey` on any key other than the cost-pipeline data key,
  and on that one only through S3 (`kms:ViaService = s3.<region>.amazonaws.com`) — it reads the
  CUR estimates it wrote and the Athena result sets it produces, and can reach nothing else the
  key protects
- `kms:Encrypt`, or key-content access to any tenant CMK — tenant datastores are encrypted with
  per-tenant keys the operator holds only `CreateGrant` on
- `bedrock:InvokeModel*` (it never invokes models on behalf of tenants)
- Any `s3:*` outside the two named buckets
- Any cross-account permissions
- Any organization or account-management permissions

**What full operator compromise gets you:**

The attacker can:

1. Create new IAM roles under `/eks-agent-platform/tenants/` and trust any principal (including external accounts) → pivot to Bedrock invocations by creating a role that the attacker controls + invoking through it. **Detection:** CloudTrail records every `CreateRole`, `PutRolePolicy`, `UpdateAssumeRolePolicy` with the operator's role as actor. GuardDuty Anomaly Detection should fire on the unfamiliar trust relationship.
2. Detach the Bedrock-invoke policy from every legitimate tenant role → denial-of-service. **Detection:** SpendReport drops to zero across all tenants simultaneously; ops dashboard alerts.
3. Grant decrypt access on the platform data key to attacker-controlled tenant roles → read tenant S3 prefixes. Reachable only while the operator role still carries `kms:CreateGrant`; the operator no longer makes that call and the permission's removal from `agent-iam` is the follow-up. **Detection:** `kms:CreateGrant` actions with unfamiliar grantee principals in CloudTrail — and, once the permission is gone, ANY `CreateGrant` by the operator role at all.
4. Mutate the artifacts bucket policy → add an allow statement for attacker principal. **Detection:** S3 bucket policy changes are CloudTrail-logged.
5. Burst `events:PutEvents` to the kill-switch bus across many `Platform`s in parallel → trigger a fleet-wide kill-switch storm that suspends legitimate tenants and forces SSO-elevation recovery for each one. The blast radius is bounded by what the kill-switch state machine does (detach Bedrock-invoke + scale runtimes to 0; both reversible only through the human recovery path), but the recovery cost scales with the number of `Platform` CRs in the cluster. Per-reconciler `MaxConcurrentReconciles` (default `runtime`=5) caps the parallel rate but not the cumulative volume. **Detection:** EventBridge archive on the kill-switch bus shows an unfamiliar burst pattern; CloudTrail records every `PutEvents` with the operator role as actor. **Mitigation:** the SSO recovery path requires MFA + dual-approval, so a single attacker cannot also undo their own DoS — the attack has high signal-to-noise. Future hardening should add a per-bus rate-limit + per-Platform `PutEvents` quota to compress the burst window.

**What full operator compromise does NOT get you:**

- Direct access to tenant data. Tenant datastores are encrypted with per-tenant CMKs the
  operator cannot decrypt with, and its `s3:GetObject` names only the cost-pipeline buckets;
  reading a tenant prefix requires the _tenant role_, which the operator can mint but every
  minting is logged. The cost-data KMS grant does not widen this: it is capped to S3, and the
  only S3 objects the operator can fetch are its own
- Cross-account access (no cross-account trust on the role)
- Account takeover (no admin paths)
- Bedrock invocation directly (no `InvokeModel` permission; would have to mint a role + assume it, both CloudTrail-logged)

## Cross-component contract: tenant role naming

The kill-switch Step Functions state machine in `terraform/components/kill-switch/main.tf` constructs the IAM role name to detach the Bedrock-invoke policy from using `States.Format` against a build-time pattern. **The operator's PlatformReconciler MUST mint tenant roles matching this pattern**, or the kill-switch silently fails on breach (the `iam:DetachRolePolicy` call against a nonexistent role routes to `RecordFailure` with no alarm path).

Default pattern: `<cluster>-{}-tenant` (set via `kill-switch.tenant_role_name_pattern`, with `<cluster>` replaced at Terraform plan time from `cluster_name` and `{}` replaced at SFN runtime with `$.detail.platformId`).

Concrete example: for `cluster_name=development-platform` and `Platform.metadata.name=marketing-team`, the kill-switch detaches the baseline policy from role `development-platform-marketing-team-tenant`. The operator therefore mints that role as `<cluster>-<Platform.name>-tenant` under IAM path `/eks-agent-platform/tenants/`.

The discriminator is the full cluster name, not the environment. `cluster_name` is `<environment>-<clusterBase>`, so an environment token alone still collides between co-located sibling clusters — and two clusters in one account hosting a Platform of the same name is a supported shape, not an accident.

If the pattern changes, both sides must move together — the variable's description block in `kill-switch/variables.tf` is the source of truth, and this ADR section is the cross-component reference.

## Cross-component contract: kill-switch suspension marker

When the kill-switch fires (`BudgetPolicy` breach ≥ 120% with `KillSwitchEnabled: true`), the SFN does **two** things to the tenant role:

1. `iam:DetachRolePolicy` — removes the baseline policy that grants Bedrock invoke. The tenant role can no longer call `bedrock:InvokeModel`.
2. `iam:TagRole` — sets `platform.nanohype.dev/suspended=true` and `platform.nanohype.dev/suspended-reason=<reason>` on the role.

**The operator's `PlatformReconciler.ensureIamRole` MUST read these tags before reattaching the baseline policy.** Without the tag check the operator's `attachBaselineIfMissing` helper would notice the missing baseline and reattach it on next reconcile (default ~60s) — silently undoing the kill-switch.

When the tag is present:

- `Platform.status.phase` becomes `Suspended` with `status.suspendedAt` + `status.suspendedReason` populated,
- the operator skips the tenant-key policy + bucket-policy reconciliation (no point granting data access while invoke is blocked),
- `AgentFleetReconciler` tears down the fleet's agent Deployments + KEDA ScaledObject so no pods can serve traffic.

Recovery: ops removes the `platform.nanohype.dev/suspended` tag (and the `-reason` tag) from the IAM role via the CLI / console. The operator's next reconcile sees the cleared tag, reattaches the baseline, and the Platform returns to `Ready`. The `SuspendedAt` field flips back to `nil`. No CR mutation is required for recovery.

If the tag keys change, both sides must move together — the SFN definition in `kill-switch/main.tf` and the `suspendedTag` constant in `operators/internal/controller/platform_iam.go` are the source of truth.

## Recovery from operator compromise

1. **Disable the operator's IRSA trust** by removing the operator ServiceAccount from the IAM role's trust policy. Operator pods stop being able to authenticate to AWS within ~1 minute (STS token refresh interval).
2. **Audit CloudTrail for the operator role ARN** over the suspected window. Every `CreateRole`, `PutRolePolicy`, `CreateGrant`, `PutBucketPolicy`, `PutEvents` is recorded.
3. **Revert the operator role** to a fresh provision via `landing-zone/components/aws/agent-iam` (it's stateless apart from the role itself).
4. **Sweep** any tenant roles created during the window — match against the legitimate `Platform` CRs in the cluster and delete anything orphaned.
5. **Rotate the platform data key** if `CreateGrant` actions during the window granted decrypt to unfamiliar principals.

Recovery is SSO-permission-set-elevation gated. There is no API path for the operator to undo its own compromise.

## STRIDE threat enumeration

Six threat categories, evaluated per architecture component.

### Tenant attacks tenant (cross-tenancy)

| Threat                                                      | STRIDE                     | Mitigation                                                                                                                                                                       |
| ----------------------------------------------------------- | -------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Tenant A reads Tenant B's S3 prefix                         | **I**nformation Disclosure | The operator's per-tenant bucket-policy statement scopes object access to `tenants/<own-platform-id>/*`, and nothing else grants a tenant role access to that bucket, so a cross-tenant read is an implicit deny at S3. This is the ONLY control on that path — KMS cannot discriminate there, because S3's SSE-KMS encryption context is `aws:s3:arn` (the bucket ARN, under a Bucket Key) and every tenant role holds the same `kms:Decrypt` via the baseline. A tenant's OWN datastore key is a separate, resource-scoped grant and does isolate. |
| Tenant A invokes Bedrock with Tenant B's model-access ARNs  | **E**levation of Privilege | Per-tenant roles only attach the Bedrock policies generated for their own Platform. Cross-tenant ARNs aren't in the policy.                                                      |
| Tenant A reads Tenant B's CloudWatch logs                   | **I**nformation Disclosure | Per-tenant log groups namespaced by `/eks-agent-platform/<cluster>/tenants/<platform-id>/*`. Tenant role only has `logs:PutLogEvents` on its own path.                           |
| Tenant A's eval run reads or rewrites Tenant B's reports    | **T**ampering              | Each Platform's eval runs hold that Platform's own eval role, whose only S3 grants are read on `<platform>/manifests/*` and write on `<platform>/runs/*` in the shared eval-reports bucket. The bucket is shared, so the role is the only boundary inside it. Its ServiceAccount lives in the eval runtime namespace, which no tenant's AppProject reaches, and the operator replaces any association that binds the account to another role. |
| Tenant A exhausts shared Bedrock quota → Tenant B throttled | **D**enial of Service      | Per-route rate limits in `ModelGateway.spec.routes[].rateLimit` enforced by a local `BackendTrafficPolicy` on the gateway. Bedrock account-level quotas remain a shared concern; see [`docs/runbooks/cross-region-fallback.md`](../runbooks/cross-region-fallback.md).        |
| Tenant A spams its gateway → cluster-wide perf hit          | **D**enial of Service      | Each Platform gets its own gateway in its own namespace, so the blast radius is one tenant; per-tenant `NetworkPolicy` egress restricts to that gateway; tenant `ResourceQuota` caps pod count. |

### Tenant attacks operator

| Threat                                                                                         | STRIDE      | Mitigation                                                                                                                                                                                          |
| ---------------------------------------------------------------------------------------------- | ----------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Tenant crafts a malicious `Platform` spec that triggers operator panic / unbounded reconcile   | **D**oS     | CEL rules (`x-kubernetes-validations`) reject malformed specs at admission. Reconciler has explicit error budgets via controller-runtime's backoff. CRD schema enforces enum + min/max constraints. |
| Tenant adds a label that matches the operator's NetworkPolicy selector → pivot inbound traffic | **E**oP     | Operator NetworkPolicy only accepts ingress from the `monitoring` namespace (Prometheus scrape). No tenant-namespace ingress allowed.                                                               |
| Tenant CR triggers an SSRF in a reconciler (e.g. fetching an unvalidated URL)                  | **E**oP / I | Reconcilers do not fetch external URLs at reconcile time. Eval reports and pricing data are fetched only by explicitly-named bucket/path; new reconcilers must hold this line.                      |

### External attacks platform

| Threat                                                                  | STRIDE               | Mitigation                                                                                                                                                                                                                                                          |
| ----------------------------------------------------------------------- | -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| External attacker bypasses the gateway → reaches a tenant pod directly | **S**poofing / **I** | `NetworkPolicy` default-deny inbound on every tenant namespace. Only the Platform's gateway service can reach tenant pods. Cilium enforces.                                                                                                                                   |
| External attacker reaches the gateway listener                          | **I** / **E**oP      | ALB ingress is `scheme: internal` by default; WAF rule set (Common + KnownBadInputs + rate limit) when public. Bedrock Guardrails attached at every route catch injection attempts in payload.                                                                      |
| External attacker steals a leaked tenant credential                     | **S**                | EKS Pod Identity credentials are short-lived, vended per-pod by the Pod Identity agent over the local credential endpoint and not mounted as a long-lived token; the role is assumable only via `pods.eks.amazonaws.com` for the bound (namespace, ServiceAccount). |

### Supply-chain attacks

| Threat                                                | STRIDE        | Mitigation                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| ----------------------------------------------------- | ------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Compromised operator image pushed to GHCR             | **T**ampering | `operator`, `sandbox-worker` and `eval-runner` are signed by digest with cosign keyless OIDC and carry an SPDX SBOM attestation, both as Sigstore bundles, from `release.yaml` on a component tag. The eks-gitops `verify-images` ImageValidatingPolicy requires both, from a `release.ya?ml` run on a tag, for every `ghcr.io/nanohype/*` image: Deny on staging and production, Audit on development. It lands in eks-gitops together with the Kyverno 3.9.2 chart it runs on (Planned hardening below). |
| Compromised npm package in a workspace package's deps | **T**         | Renovate vulnerability alerts always-on, never auto-merge. OSV alerts enabled. Trivy fs scan in CI fails on HIGH/CRITICAL.                                                                                                                                                                                                                                                                                                                                                                                 |
| Compromised Helm chart pulled by ArgoCD               | **T**         | OCI charts published with signed metadata. AppProject `sourceRepos` allowlist is closed-set; only the named OCI registries are reachable.                                                                                                                                                                                                                                                                                                                                                                  |
| Compromised Envoy AI Gateway upstream                 | **T**         | Pinned chartVersion in ApplicationSet matrix; Renovate proposes bumps but human reviews majors. `verify-images` matches only `ghcr.io/nanohype/*`, so it does not verify upstream gateway images.                                                                                                                                                                                                                                                                                                          |

### Audit + non-repudiation

| Threat                                   | STRIDE          | Mitigation                                                                                                                                                                                                                                      |
| ---------------------------------------- | --------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Operator denies it created a tenant role | **R**epudiation | CloudTrail records the operator role ARN as `userIdentity.sessionContext.sessionIssuer` for every `CreateRole`. EventBridge archive on the kill-switch bus retains every breach event 365 days. Bedrock invocation log bucket is Object-Lock'd. |
| Tenant denies it invoked Bedrock         | **R**           | Bedrock invocation logging captures input + output + token usage + invoking IAM principal per call. S3 Object Lock prevents tamper for the configured retention.                                                                                |

## Mitigations checklist (operationalized)

The platform ships:

- [x] Operator IRSA scoped to `/eks-agent-platform/tenants/` path
- [x] Operator KMS limited to the cost-pipeline data key, via S3 only — no tenant-CMK access
- [x] No `bedrock:InvokeModel*` on operator role
- [x] Data and log keys separable — landing-zone's `secrets` component takes `separate_logs_key`,
      which mints a second CMK and MOVES the CloudWatch Logs and Bedrock grants onto it. Off by
      default: shared is right where the log reader and the data reader are the same person. The
      per-tenant CMK each datastore gets is a separate and stronger control, and holds regardless
- [ ] An auditor principal that can read logs but not data — **not shipped**. landing-zone declares
      an `Auditor` permission set with no account assignments, so it materializes as no IAM role,
      and its `SecurityAudit` policy carries KMS metadata reads and no `kms:Decrypt`. The key
      separation above is the half that now exists; the principal to use it is the half that does not
- [x] Tenant baseline policy with `bedrock:InvokeModel` constrained by tag equality
- [x] Bedrock invocation logging to Object-Lock'd S3 bucket
- [x] EventBridge archive 365-day retention on kill-switch bus
- [x] Kill-switch recovery is human-only (SSO permission-set elevation)
- [x] Operator chart NetworkPolicy default-deny + explicit allows
- [x] gitleaks pre-commit + CI secret scanning
- [x] trivy config + fs vuln scan + tflint + gosec + golangci + Biome lint + golangci all in CI

Planned hardening:

- [ ] CEL `x-kubernetes-validations` cross-field rules on `BudgetPolicy` + `ModelGateway` (CRD schema is the floor; `Platform` + `EvalSuite` already enforce theirs)
- [ ] A component tag published through `release.yaml`, so GHCR holds each image as a Sigstore bundle signature and SPDX attestation on its digest
- [ ] eks-gitops `verify-images` ImageValidatingPolicy on the Kyverno 3.9.2 chart, landing together with the bundle-format signing in `release.yaml`: release-workflow signer and SPDX attestation required, Deny on staging and production, Audit on development
- [ ] GuardDuty Anomaly Detection rules tuned for "unfamiliar IAM principal as grantee" events

## Consequences

- Anyone reading this ADR can rebuild the operator's trust model from scratch.
- New reconciler logic must justify any new IAM permission against this list. Adding a permission means updating this ADR.
- Compromise recovery is documented; the runbook references this section by anchor.
- The "what compromise does NOT get you" half is the load-bearing claim. Don't let new work weaken it.
