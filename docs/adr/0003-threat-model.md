# ADR 0003 — Threat model + operator IAM blast radius

## Status

Accepted (2026-05-15).

## Context

This platform is a multi-tenant control plane that hands out IAM-backed access to Bedrock. The operator is the component that mints and writes the tenant IAM roles, so the reach of its own IAM role is what defines the platform's security posture. The trust boundary and assumed adversaries are written down here so reconciler design choices can be evaluated against this contract.

## Decision

This ADR captures (1) the operator's IAM blast radius — what it can do, what it cannot, what happens if it's compromised — and (2) a STRIDE-style threat enumeration with mitigations.

## Operator IAM blast radius

The operator pod assumes the IRSA role that landing-zone's `components/aws/agent-iam` provisions: `<cluster>-agent-platform-operator` under the IAM path `/eks-agent-platform/`, trusted only through the cluster's OIDC provider and only for the `eks-agent-platform/operator` ServiceAccount. Its permission set is the union of grants from three Terraform components:

- `agent-iam` owns the role and its one inline policy, `aws_iam_role_policy.operator`, which carries every IAM, EKS, S3 bucket-policy, Scheduler, SSM, EventBridge and AMP statement below.
- `cost-access` attaches `aws_iam_policy.operator_cost` through `aws_iam_role_policy_attachment.operator_cost`: Athena, Glue, the Athena results and CUR buckets, the cost-pipeline key and CloudWatch reads. The pipeline itself is account-scoped in `cost-pipeline`; the grant is per-cluster, so it lives in its per-cluster counterpart.
- `kill-switch` names the role in the breach bus's resource policy, `aws_cloudwatch_event_bus_policy.operator_put`.

Where agent-iam's `operator_permissions_boundary_arn` is set, that boundary caps the role as well, and the effective set is the table below intersected with it. The "Provisioned in" column names the grant for each row. The AWS calls the operator makes are the methods on the interfaces in `operators/internal/awsclients/`. The role also holds `iam:UntagRole`, `iam:UpdateRole` and `eks:UpdatePodIdentityAssociation`, which appear on no interface, so the reconcilers never exercise them; the "Why" column marks each.

| Permission | Scope | Provisioned in | Why | Risk if compromised |
| ---------- | ----- | -------------- | --- | ------------------- |
| `iam:GetRole`, `DeleteRole`, `TagRole`, `UntagRole`, `ListAttachedRolePolicies`, `ListRolePolicies`, `GetRolePolicy`, `UpdateAssumeRolePolicy` | Roles under `/eks-agent-platform/tenants/`, and root-path roles named `<cluster>-*-tenant` | `agent-iam` (`aws_iam_role_policy.operator`, Sid `TenantRoleRead`) | Read and retire the tenant, session and eval roles, and refresh session and eval trust. The root-path name lets the pre-create `GetRole` resolve to `NoSuchEntity`. The IAM interface declares no `UntagRole` | No boundary condition. `UpdateAssumeRolePolicy` points any tenant-path role at a principal the attacker holds (attacks 1 and 3); `UntagRole` lifts a kill-switch suspension (attack 5); `DeleteRole` is denial of service. |
| `iam:CreateRole`, `AttachRolePolicy`, `DetachRolePolicy`, `PutRolePolicy`, `DeleteRolePolicy` | Roles under `/eks-agent-platform/tenants/`, only while `iam:PermissionsBoundary` is the tenant boundary | `agent-iam` (Sid `TenantRoleWriteWithBoundary`) | Mint the tenant, session and eval roles; attach the baseline and `spec.identity.extraPolicyArns`; write the inline policies | The condition fixes the ceiling, not the trust policy and not which tenant's resources a policy names. Every tenant role carries the boundary, so every tenant role is writable up to the boundary's `TenantWorkloadCeiling`, whose `Resource` is `*` (attacks 1 and 3). A role outside the path, or one without the boundary, is out of reach. |
| `eks:CreatePodIdentityAssociation`, `DeletePodIdentityAssociation`, `DescribePodIdentityAssociation`, `ListPodIdentityAssociations`, `UpdatePodIdentityAssociation` | This cluster and its associations | `agent-iam` (Sid `TenantPodIdentityAssociations`) | Bind each Platform's `tenant-runtime`, `<platform>-gateway` and eval ServiceAccounts to their roles. The EKS interface declares no `UpdatePodIdentityAssociation` | Binds any ServiceAccount in the cluster to any tenant-path role, so a pod running under that ServiceAccount holds the role (attack 3). Deleting an association is denial of service. |
| `iam:PassRole` | Roles under `/eks-agent-platform/tenants/`, `iam:PassedToService` = `pods.eks.amazonaws.com` | `agent-iam` (Sid `PassTenantRoleToPodIdentity`) | Required by `CreatePodIdentityAssociation` | Constrained to EKS Pod Identity; cannot hand a role to any other service. |
| The `TenantRoleRead` verbs plus `iam:UpdateRole`; the `TenantRoleWriteWithBoundary` verbs, with the same boundary condition | Root-path roles named `<cluster>-*-session` | `agent-iam` (Sids `PlatformSessionRoleRead`, `PlatformSessionRoleWriteWithBoundary`) | The operator creates the session role under the tenant path (`platform_session_iam.go`), so these statements serve its pre-create `GetRole`. The IAM interface declares no `UpdateRole` | Same shape as the two tenant rows, for any role whose name matches. |
| The `TenantRoleRead` verbs; the `TenantRoleWriteWithBoundary` verbs, with the same boundary condition | Roles named `*-scheduler-invoke`, at any path | `agent-iam` (Sids `SchedulerInvokeRoleRead`, `SchedulerInvokeRoleWriteWithBoundary`) | Mint and retire the EventBridge Scheduler invoke role, `<cluster>-<platform>-scheduler-invoke` at the root path | The unconditioned verbs reach every role in the account whose name ends in `-scheduler-invoke`, whether the operator minted it or not (attack 1). |
| `s3:GetBucketPolicy`, `PutBucketPolicy`, `DeleteBucketPolicy` | The model-artifacts bucket only | `agent-iam` (Sid `ArtifactBucketPolicy`) | Write each Platform's `TenantAccess-<platform>` statements and the `DenyInsecureTransport` baseline; delete the policy when removing a finalizing Platform's statements leaves none | The operator owns the whole bucket policy and can grant object access on every tenant prefix to any principal in the account, itself included, and write and delete access to principals in other accounts (attacks 3 and 4). The eval-reports policy is terraform-owned and out of reach. |
| `scheduler:GetScheduleGroup`, `CreateScheduleGroup`, `ListTagsForResource`, `TagResource` | Schedule groups named `<environment>-*` | `agent-iam` (Sid `TenantScheduleGroup`) | One schedule group for each tenant that declares `eventBridgeScheduler`, and its `PlatformId`, `Environment` and `ManagedBy` tags converged on each reconcile | Create, read and tag only; no schedule or group deletion, and no tag removal. A retagged `PlatformId` moves that group's schedule invocations to another Platform's cost. |
| `ssm:GetParameter`, `GetParameters`, `GetParametersByPath` | `parameter/eks-agent-platform/*` | `agent-iam` (Sid `SSMRead`) | Load the operator configuration and each tenant's key ARN | Reads every `/eks-agent-platform/` parameter in the account and region, other clusters' and the `org/` subtree included. |
| `events:PutEvents` | Every event bus in the account and region (`event-bus/*`); the `<cluster>-killswitch` bus also admits the role through its resource policy | `agent-iam` (Sid `KillSwitchEvents`); `kill-switch` (`aws_cloudwatch_event_bus_policy.operator_put`) | Publish `BudgetBreach` (budget reconciler) and `BurnRateBreach` (slo reconciler) events | Forged events suspend any Platform and page on-call (attack 5). Within one account the identity grant alone authorizes `PutEvents`, so the reach is every bus in the region, not only the kill-switch bus. |
| `aps:QueryMetrics`, `GetLabels`, `GetSeries`, `GetMetricMetadata` | Every AMP workspace in the account and region | `agent-iam` (Sid `AMPQuery`) | Burn-rate windows for the slo reconciler | Read-only, across every workspace in the account and region. |
| `athena:StartQueryExecution`, `GetQueryExecution`, `GetQueryResults`, `StopQueryExecution`, `GetWorkGroup` | This cluster's Athena workgroup | `cost-access` (`aws_iam_policy.operator_cost`, Sid `AthenaQuery`) | Query CUR for per-Platform spend | Query-only. No data-modification path. |
| `glue:GetDatabase`, `GetTable`, `GetTables`, `GetPartitions` | The cost-pipeline catalog, database and tables | `cost-access` (Sid `GlueRead`) | Read the CUR schema | Read-only. |
| `s3:GetObject`, `PutObject`, `AbortMultipartUpload`, `ListMultipartUploadParts`; `s3:ListBucket`, `GetBucketLocation`, `ListBucketMultipartUploads` | Objects under `results/<cluster>/` in the Athena results bucket; the bucket itself for the bucket-level actions | `cost-access` (Sids `AthenaResultObjects`, `AthenaResultsBucket`) | Athena writes and reads result sets under the caller's identity | Overwrites only this cluster's results; lists key names across the shared results bucket. |
| `s3:GetObject`, `ListBucket` | The CUR bucket | `cost-access` (Sid `CurRead`) | Athena reads the CUR export under the caller's identity | Read-only, but the CUR covers the whole account's billing. |
| `kms:Decrypt`, `GenerateDataKey`, `DescribeKey` | The cost-pipeline key (`data_kms_key_arn`, published under `/eks-agent-platform/org/cost-pipeline/`), `kms:ViaService` = `s3.<region>.amazonaws.com` | `cost-access` (Sid `CostDataKMS`) | Read and write the SSE-KMS Athena result sets | Usable only through S3. Where the same key encrypts the model-artifacts bucket, it decrypts tenant objects for the operator once the bucket policy admits it (attack 3). |
| `cloudwatch:GetMetricStatistics`, `GetMetricData`, `ListMetrics` | `*` | `cost-access` (Sid `BedrockMetrics`) | Bedrock invocation metrics | Read-only. |

**Operator does not have:**

- A role creation, or an inline or attached policy change, on any role that lacks the tenant boundary. Every `CreateRole`, `AttachRolePolicy`, `DetachRolePolicy`, `PutRolePolicy` and `DeleteRolePolicy` requires it; the trust-policy write, `UpdateAssumeRolePolicy`, does not (attack 1). The boundary denies `organizations:*`, `account:*`, `sts:AssumeRole`, and `iam:*` except passing a `*-scheduler-invoke` role to the Scheduler service.
- `iam:CreatePolicy`, `CreatePolicyVersion` or `SetDefaultPolicyVersion` on anything, or any IAM permission on its own role. It cannot widen the tenant boundary, edit the shared baseline, or change itself.
- Any KMS action from `agent-iam`. From `cost-access` it holds `Decrypt`, `GenerateDataKey` and `DescribeKey` on the cost-pipeline key, through S3 only. It holds no `kms:CreateGrant`, `PutKeyPolicy` or key-deletion action on any key, so it cannot change who a key admits.
- Object access to the model-artifacts or eval-reports buckets or to any tenant store, or any DynamoDB, SQS or Secrets Manager action.
- Any `bedrock:` action. It neither invokes nor introspects models.
- Cross-account permissions, or trust from anything other than this cluster's OIDC provider for `eks-agent-platform/operator`.
- Organization or account-management permissions.

**What full operator compromise gets you:**

The attacker can:

1. **Hold a role it trusts.** `CreateRole` under the tenant path accepts any trust policy, other accounts included, as long as the role carries the boundary, and `UpdateAssumeRolePolicy` points an existing tenant-path role at a new principal with no condition at all. The attacker then writes that role's policies up to `TenantWorkloadCeiling`, whose actions include Bedrock invoke, DynamoDB item reads and writes, S3 object reads and writes, `secretsmanager:GetSecretValue`, SQS, SES, Scheduler, and `kms:Encrypt`, `Decrypt` and `GenerateDataKey`, all on `Resource: "*"`. That reaches every resource in the account whose resource policy lets a same-account identity policy authorize the call, unless an SCP or RCP attached to the account denies it. `UpdateAssumeRolePolicy` and `DeleteRole` carry no boundary condition, so they also reach any role named `<cluster>-*-tenant`, `<cluster>-*-session` or `*-scheduler-invoke` that the operator did not mint; such a role keeps its own policies, not the tenant ceiling, so where the account holds one, pointing it at the attacker yields whatever it was granted. **Detection:** CloudTrail records `CreateRole`, `UpdateAssumeRolePolicy`, `PutRolePolicy` and `AttachRolePolicy` with the operator role as actor and the full document in `requestParameters`. The operator writes three trust principals and no others: `pods.eks.amazonaws.com` for tenant and eval roles, the Platform's own tenant role for its session role, and `scheduler.amazonaws.com` for its scheduler-invoke role.
2. **Deny service to every tenant.** Detach the baseline from tenant roles, delete their inline policies, delete the roles, or delete their Pod Identity associations. **Detection:** CloudTrail records each `DetachRolePolicy`, `DeleteRolePolicy`, `DeleteRole` and `DeletePodIdentityAssociation` with the operator role as actor. While the legitimate operator still runs, its next reconcile of an unsuspended Platform reattaches a detached baseline.
3. **Read another tenant's data through a role the operator controls.** The per-tenant key does not stop this. A tenant reaches its own key through the `tenant-key-access` inline policy, which names one key ARN, and tenant-substrate creates that key (`aws_kms_key.tenant`) with no `policy` argument, so AWS applies its default key policy: the account root holds `kms:*`, and an identity policy alone authorizes use of the key. The data CMK (landing-zone's `secrets` component, `aws_kms_key.secrets`) delegates to IAM the same way through its `EnableRootAccount` statement. No KMS grant is involved in any route below. Tenant B's data is reachable three ways:
   - _Become tenant B._ Point B's tenant role at the attacker with `UpdateAssumeRolePolicy` (attack 1), or run a pod under B's `tenant-runtime` ServiceAccount: the operator's ClusterRole creates pods and Deployments in every namespace, and EKS Pod Identity hands that pod B's role; admission policy in the cluster is the only thing that can refuse the pod. Either way the attacker holds B's own `datastore-access`, `tenant-key-access` and `tenant-secrets` policies and B's `TenantAccess-<platform>` statements on the model-artifacts bucket. The pod route writes nothing to IAM.
   - _Widen tenant A's role toward B._ `PutRolePolicy` on A's role naming B's key, B's secrets, B's datastores or `tenants/<B>/*` in the model-artifacts bucket. The boundary admits it, because `TenantWorkloadCeiling` lists those actions on `Resource: "*"`, and B's key admits it, because its policy defers to IAM. A model-artifacts read needs no KMS statement at all: every tenant role already holds the baseline's `ModelArtifactsDataKMS` decrypt through S3.
   - _Read model-artifacts as the operator._ `PutBucketPolicy` adds a statement granting the operator role `s3:GetObject` on `tenants/*`. The objects are SSE-KMS under agent-iam's `data_kms_key_arn`, and `CostDataKMS` allows decrypt through S3 on cost-pipeline's `data_kms_key_arn`. This route is reachable exactly when those two inputs name the same key, no permissions boundary set through `operator_permissions_boundary_arn` withholds `s3:PutBucketPolicy` or `kms:Decrypt` or explicitly denies `s3:GetObject`, and no SCP or RCP attached to the account denies one of those calls. Leaving `s3:GetObject` out of the boundary does not close it: a bucket-policy statement that names the operator's role session ARN, rather than the role ARN, grants that session directly, and a permissions boundary's implicit deny does not limit such a grant.

   The same widening reaches past tenants: `secretsmanager:GetSecretValue` together with `kms:Decrypt` on the data CMK reads the secrets landing-zone's `secrets` component stores. landing-zone's `DenyDirectUseOfPlatformKeys` SCP blocks none of these routes. It denies only KMS calls that arrive without `kms:ViaService` on keys aliased `alias/*-platform-secrets` or `alias/*-platform-logs`, it leaves tenant keys out by design, and its org-scp leaf ships it with `target_ids = []`, so it governs no account until someone attaches it. Where it is attached, it blocks one variant: a direct `kms:Decrypt` on the data CMK with ciphertext the attacker already holds. **Detection:** CloudTrail records each `UpdateAssumeRolePolicy`, `PutRolePolicy` and `PutBucketPolicy` with the operator role as actor and the full document. The operator writes a fixed set of inline policy names — `bedrock-model-scoping`, `datastore-access`, `capability-access`, `tenant-key-access`, `tenant-secrets`, `eval-reports-access` and `sqs-send` — and a `tenant-key-access` naming any key other than the one tenant-substrate publishes for that Platform is anomalous by construction. KMS `Decrypt` events name both the key and the calling role, so tenant A's role decrypting with B's key shows directly. landing-zone's `org-compliance` trail, where `enable_cloudtrail` is set, records S3 object-level events for every bucket, which covers the model-artifacts reads. The pod route writes nothing to IAM: its record is the cluster's Kubernetes audit log, where that log is enabled, and the tenant role's own calls. **Mitigation:** detection and the recovery below; nothing in this repository or landing-zone prevents it. An explicit key policy on each tenant-substrate key that admits only that tenant's role would close the widening route for keys, since the operator holds no `kms:PutKeyPolicy`. It would not close the other two routes.
4. **Rewrite the model-artifacts bucket policy.** The bucket's public-access block (`block_public_policy`, `restrict_public_buckets`) rejects a public grant. A grant to another account's principal cannot read an existing object, because decrypting one takes the data CMK, whose key policy admits only this account and named services. The same grant can list key names, delete objects and their versions, and write objects whose request names SSE-S3 (`x-amz-server-side-encryption: AES256`): S3 applies the bucket's default SSE-KMS only to a request that names no encryption, and no statement the operator writes denies a request that names another. A principal in any account the attacker controls can therefore replace or delete a tenant's model artifacts, while reading them takes a principal in this account (attack 3). Dropping a `TenantAccess-<platform>` statement or the `DenyInsecureTransport` baseline is a further effect. **Detection:** CloudTrail records `PutBucketPolicy` and `DeleteBucketPolicy`; the operator writes only the `DenyInsecureTransport` and `TenantAccess-<platform>` / `TenantAccess-<platform>-List` Sids. The `org-compliance` trail's S3 object-level events, where `enable_cloudtrail` is set, record each write and delete with the calling principal, and a principal outside this account writing to the bucket is anomalous by construction.
5. **Forge governance events and lift suspensions.** A `PutEvents` onto the kill-switch bus with source `governance.nanohype.dev/budget`, detail-type `BudgetBreach` and severity `critical` runs the state machine for whatever `platformId` the event names: it detaches the baseline from `<cluster>-<platformId>-tenant` and tags the role suspended, and the operator then tears down that Platform's agent Deployments. A forged `BurnRateBreach` (source `governance.nanohype.dev/slo`) at severity `critical` reaches the critical alerts topic and pages. The identity grant covers `event-bus/*`, so the same forgery works on any other bus in the account and region whose rules match custom sources. The attacker holds the credentials, so no reconciler's `MaxConcurrentReconciles` bounds the rate. In the other direction, `UntagRole` alone undoes a real suspension — removing the suspension tags is the documented recovery, and the operator's next reconcile reattaches the baseline — so a compromised operator can lift the kill-switch from a Platform that breached its budget. **Detection:** the bus archive retains every event published to the kill-switch bus for 365 days. The IAM interface declares no `UntagRole`, so any `UntagRole` in CloudTrail with the operator role as actor is anomalous by construction.

**What full operator compromise does NOT get you:**

- Tenant data under the operator role's own identity, other than the model-artifacts route in attack 3. Its object grants cover only the Athena results prefix and the CUR bucket, and it holds no DynamoDB, SQS, Secrets Manager or tenant-key permission. Every other read goes through a role the operator writes or a pod it schedules, which are the routes attack 3 lists and the records it names.
- A role above the tenant ceiling that it mints itself: every create, attach and inline-policy write requires the boundary, and it cannot edit the boundary or the baseline. The exception is a pre-existing role that matches its name patterns (attack 1).
- Any change to who a KMS key admits: no grant, key-policy or deletion action on any key.
- Cross-account access as itself: the role trusts only the cluster's OIDC provider and holds no `sts:AssumeRole`. Roles it mints can trust another account (attack 1).
- Organization or account changes, or any change to its own role: its ARN sits under `/eks-agent-platform/`, outside every resource pattern in its policy.
- Bedrock invocation directly (no `bedrock:` action; invoking means minting or repointing a tenant role, which CloudTrail records).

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

1. **Cut the operator role off.** Replace its trust policy with a deny so no new session starts, then delete its inline `operator` policy and detach `operator_cost`. Credentials already issued stay valid until they expire, and IAM evaluates the role's policies on every request, so removing the policies is what stops a live session. Until those credentials expire, the kill-switch bus policy still admits them for `PutEvents`.
2. **Audit CloudTrail for the operator role ARN** over the suspected window: `CreateRole`, `UpdateAssumeRolePolicy`, `PutRolePolicy`, `AttachRolePolicy`, `DetachRolePolicy`, `DeleteRolePolicy`, `DeleteRole`, `TagRole`, `UntagRole`, `PutBucketPolicy`, `DeleteBucketPolicy`, `CreatePodIdentityAssociation`, `UpdatePodIdentityAssociation` and `DeletePodIdentityAssociation`. Check the Kubernetes audit log for pods and Deployments the operator's ServiceAccount created under a tenant ServiceAccount, and the kill-switch bus archive for the events it published.
3. **Revert the operator role** to a fresh provision via `landing-zone/components/aws/agent-iam` (it's stateless apart from the role itself).
4. **Sweep** every role the operator can write, not only those created in the window. Delete any role under the tenant path, or matching the session and scheduler-invoke patterns, that no `Platform` CR accounts for — in this cluster or in a sibling cluster sharing the account, since siblings mint under the same path. On the rest, remove any trust principal other than the three the operator writes, any inline policy outside its fixed names, and any attached policy other than the baseline and that Platform's `extraPolicyArns`. On the model-artifacts bucket, remove any statement other than `DenyInsecureTransport` and the `TenantAccess-<platform>` pairs, and in the cluster any Pod Identity association the operator did not create. An object written in the window by any principal other than its Platform's tenant role is a replacement: the bucket is versioned, so restore the prior version, which the bucket keeps for agent-iam's `artifacts_lifecycle_noncurrent_expiration_days` unless the attacker deleted that version too. The operator rewrites its own inline policies, reattaches the baseline and refreshes session and eval trust on reconcile, but it deletes no inline policy it does not own, detaches no extra policy and never rewrites a tenant role's trust, so those leftovers survive a restart.
5. **Treat whatever an altered role could reach as read.** For each role that was repointed, widened, or run in a pod the operator created, list the resources its policies named and rotate the credentials among them — Secrets Manager secrets, including a tenant's RDS master secret and cache auth secret. CloudTrail for that role shows which it used: `Decrypt` names the key, `GetSecretValue` the secret. Rotating a KMS key does not undo the exposure: rotation keeps the old key material for existing ciphertext, and plaintext already read stays read.

The operator role holds no IAM permission on itself — its ARN is outside every resource pattern in its policy — so it cannot undo these steps.

## STRIDE threat enumeration

Six threat categories, evaluated per architecture component.

### Tenant attacks tenant (cross-tenancy)

| Threat                                                      | STRIDE                     | Mitigation                                                                                                                                                                       |
| ----------------------------------------------------------- | -------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Tenant A reads Tenant B's S3 prefix                         | **I**nformation Disclosure | The operator's per-tenant bucket-policy statement scopes object access to `tenants/<own-platform-id>/*`, and no other policy the operator generates grants a tenant role access to that bucket, so a cross-tenant read is an implicit deny at S3. This is the ONLY control on that path — KMS cannot discriminate there, because S3's SSE-KMS encryption context is `aws:s3:arn` (the bucket ARN, under a Bucket Key) and every tenant role holds the same `kms:Decrypt` via the baseline. A managed policy attached through `spec.identity.extraPolicyArns` is outside that guarantee: the boundary allows `s3:GetObject` and `kms:Decrypt` on `*`, so whoever writes that field decides whether it opens another tenant's prefix or key. A tenant's own key is separate: its `tenant-key-access` policy names that one key ARN, and the key's policy defers to IAM, so the key isolates tenants as far as the policies on the other tenants' roles do. |
| Tenant A invokes Bedrock with Tenant B's model-access ARNs  | **E**levation of Privilege | Per-tenant roles only attach the Bedrock policies generated for their own Platform. Cross-tenant ARNs aren't in the policy.                                                      |
| Tenant A reads Tenant B's CloudWatch logs                   | **I**nformation Disclosure | Per-tenant log groups namespaced by `/eks-agent-platform/<cluster>/tenants/<platform-id>/*`. Tenant role only has `logs:PutLogEvents` on its own path.                           |
| Tenant A's eval run reads or rewrites Tenant B's reports    | **T**ampering              | Each Platform's eval runs hold that Platform's own eval role, whose only S3 grants are read on `<platform>/manifests/*` and write on `<platform>/runs/*` in the shared eval-reports bucket. The bucket is shared, so the role is the only boundary inside it. Its ServiceAccount lives in the eval runtime namespace, which no tenant's AppProject reaches, and the operator replaces any association that binds the account to another role. |
| Tenant A exhausts shared Bedrock quota → Tenant B throttled | **D**enial of Service      | Per-route rate limits in `ModelGateway.spec.routes[].rateLimit` enforced by a local `BackendTrafficPolicy` on the gateway. Bedrock account-level quotas remain a shared concern; see [`docs/runbooks/cross-region-fallback.md`](../runbooks/cross-region-fallback.md).        |
| Tenant A spams its gateway → cluster-wide perf hit          | **D**enial of Service      | Each Platform gets its own gateway in its own namespace, so the blast radius is one tenant; per-tenant `NetworkPolicy` egress restricts to that gateway; tenant `ResourceQuota` caps pod count. |

### Tenant attacks operator

| Threat                                                                                         | STRIDE      | Mitigation                                                                                                                                                                                          |
| ---------------------------------------------------------------------------------------------- | ----------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Tenant crafts a malicious `Platform` spec that triggers operator panic / unbounded reconcile   | **D**oS     | CEL rules (`x-kubernetes-validations`) reject malformed specs at admission. Reconciler has explicit error budgets via controller-runtime's backoff. CRD schema enforces enum + min/max constraints. |
| Tenant adds a label that matches the operator's NetworkPolicy selector → pivot inbound traffic | **E**oP     | Operator NetworkPolicy accepts ingress only on the metrics port, from the namespaces and pod labels `networkPolicy.metricsScrapers` names (by default the `monitoring` namespace). The chart's values set it, not a tenant, so no tenant namespace is admitted unless the platform names one.                                                               |
| Tenant pod wears Envoy Gateway's proxy labels → takes the gateway's TCP 443 to any address     | **E**oP     | `gateway-egress` and its Cilium twin select the gateway's Envoy pods by Envoy Gateway's three labels and allow them TCP 443 to any address, the one route to a model. A pod a tenant ships wearing the same labels would reach Bedrock with the tenant's role, past the gateway's guardrail, attribution and rate limits. The selector relies on an admission policy holding those labels to Envoy Gateway's own chain, on create and on update, in an object's labels and in its pod template: in a tenant namespace, a Deployment carrying them only from Envoy Gateway's ServiceAccount, a ReplicaSet only from the deployment controller, and a Pod only from the ReplicaSet controller (Planned hardening below). |
| Tenant CR triggers an SSRF in a reconciler (e.g. fetching an unvalidated URL)                  | **E**oP / I | Reconcilers do not fetch external URLs at reconcile time. Eval reports and pricing data are fetched only by explicitly-named bucket/path; new reconcilers must hold this line.                      |

### External attacks platform

| Threat                                                                  | STRIDE               | Mitigation                                                                                                                                                                                                                                                          |
| ----------------------------------------------------------------------- | -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| External attacker bypasses the gateway → reaches a tenant pod directly | **S**poofing / **I** | `NetworkPolicy` default-deny inbound on every tenant namespace (`tenant-ingress`). It admits the namespace's own pods on the gateway's port, and the metrics scrapers `networkPolicy.tenantMetricsScrapers` names (by default the `monitoring` namespace), which the chart's values set, not a tenant. Cilium enforces. |
| External attacker reaches the gateway listener                          | **I** / **E**oP      | ALB ingress is `scheme: internal` by default; WAF rule set (Common + KnownBadInputs + rate limit) when public. A route's Bedrock guardrail catches injection in the payloads it reaches; `GuardrailUnenforced` names each route served without one on every call.   |
| External attacker steals a leaked tenant credential                     | **S**                | EKS Pod Identity credentials are short-lived, vended per-pod by the Pod Identity agent over the local credential endpoint and not mounted as a long-lived token; the role is assumable only via `pods.eks.amazonaws.com` for the bound (namespace, ServiceAccount). |

### Supply-chain attacks

| Threat                                                | STRIDE        | Mitigation                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| ----------------------------------------------------- | ------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Compromised operator image pushed to GHCR             | **T**ampering | `operator`, `sandbox-worker` and `eval-runner` are signed by digest with cosign keyless OIDC and carry an SPDX SBOM attestation, both as Sigstore bundles, from `release.yaml` on a component tag. The eks-gitops `verify-images` ImageValidatingPolicy requires both, from a `release.ya?ml` run on a tag, for every `ghcr.io/nanohype/*` image: Deny on staging and production, Audit on development. It lands in eks-gitops together with the Kyverno 3.9.2 chart it runs on (Planned hardening below). |
| Compromised npm package in a workspace package's deps | **T**         | Renovate vulnerability alerts always-on, never auto-merge. OSV alerts enabled. Trivy fs scan in CI fails on HIGH/CRITICAL. pnpm resolves only releases at least three days old (`minimumReleaseAge`) and rejects a lockfile that pins a younger one.                                                                                                                                                                                                                                                       |
| Compromised Helm chart pulled by ArgoCD               | **T**         | OCI charts published with signed metadata. AppProject `sourceRepos` allowlist is closed-set; only the named OCI registries are reachable.                                                                                                                                                                                                                                                                                                                                                                  |
| Compromised Envoy AI Gateway upstream                 | **T**         | Pinned chartVersion in ApplicationSet matrix; Renovate proposes bumps but human reviews majors. `verify-images` matches only `ghcr.io/nanohype/*`, so it does not verify upstream gateway images.                                                                                                                                                                                                                                                                                                          |

### Audit + non-repudiation

| Threat                                   | STRIDE          | Mitigation                                                                                                                                                                                                                                      |
| ---------------------------------------- | --------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Operator denies it created a tenant role | **R**epudiation | CloudTrail records the operator role ARN as `userIdentity.sessionContext.sessionIssuer` for every `CreateRole`. EventBridge archive on the kill-switch bus retains every breach event 365 days. Bedrock invocation log bucket is Object-Lock'd. |
| Tenant denies it invoked Bedrock         | **R**           | Bedrock invocation logging captures input + output + token usage + invoking IAM principal per call. S3 Object Lock prevents tamper for the configured retention.                                                                                |

## Mitigations checklist (operationalized)

The platform ships:

- [x] Operator role creates roles and writes or attaches their policies only while the role
      carries the tenant permissions boundary — under `/eks-agent-platform/tenants/`, or named
      `<cluster>-*-session` or `*-scheduler-invoke`
- [x] Operator KMS limited to the cost-pipeline data key, via S3 only — no tenant-CMK access
- [x] No `bedrock:InvokeModel*` on operator role
- [x] Data and log keys separable — landing-zone's `secrets` component takes `separate_logs_key`,
      which mints a second CMK and MOVES the CloudWatch Logs and Bedrock grants onto it. Off by
      default: shared is right where the log reader and the data reader are the same person. The
      per-tenant key tenant-substrate mints is a separate control: it encrypts the tenant's
      envelope-encrypted data and its RDS master and cache auth secrets, and its key policy defers
      to IAM, so it isolates tenants as far as the IAM policies naming it do
- [ ] An auditor principal that can read logs but not data — **not shipped**. landing-zone declares
      an `Auditor` permission set with no account assignments, so it materializes as no IAM role,
      and its `SecurityAudit` policy carries KMS metadata reads and no `kms:Decrypt`. The key
      separation above is the half that exists; the principal to use it is the half that does not
- [x] Tenant Bedrock invoke confined to allowlisted models: the baseline grants invoke only on
      agent-iam's `bedrock_allowed_model_ids` and their inference profiles, and the
      `bedrock-model-scoping` policy on each tenant and session role denies every model outside
      its Platform's `spec.identity`
- [x] Bedrock invocation logging to Object-Lock'd S3 bucket
- [x] EventBridge archive 365-day retention on kill-switch bus
- [ ] Kill-switch recovery that only a human can perform — **not shipped**. Recovery is removing
      the suspension tags ([`docs/runbooks/platform-suspended.md`](../runbooks/platform-suspended.md)),
      and the operator's IAM interface declares no `UntagRole`, but agent-iam grants the operator
      role `iam:UntagRole` on every tenant role, so a compromised operator can lift a suspension
      (attack 5)
- [x] Operator chart NetworkPolicy default-deny + explicit allows
- [x] gitleaks pre-commit + CI secret scanning
- [x] trivy config + fs vuln scan + tflint + gosec + golangci + Biome lint + golangci all in CI

Planned hardening:

- [ ] CEL `x-kubernetes-validations` cross-field rules on `BudgetPolicy` + `ModelGateway` (CRD schema is the floor; `Platform` + `EvalSuite` already enforce theirs)
- [ ] A component tag published through `release.yaml`, so GHCR holds each image as a Sigstore bundle signature and SPDX attestation on its digest
- [ ] eks-gitops `verify-images` ImageValidatingPolicy on the Kyverno 3.9.2 chart, landing together with the bundle-format signing in `release.yaml`: release-workflow signer and SPDX attestation required, Deny on staging and production, Audit on development
- [ ] Drop from agent-iam the actions no interface in `operators/internal/awsclients/` declares —
      `iam:UntagRole`, `iam:UpdateRole` and `eks:UpdatePodIdentityAssociation` — which takes away
      the operator's path to lifting a suspension
- [ ] An alert on operator-role IAM writes outside what the reconcilers produce: a trust principal
      other than the three the operator writes, an inline policy name outside its fixed set, a
      `tenant-key-access` naming a key other than the Platform's own, and any `UntagRole`
- [ ] An explicit key policy on each tenant-substrate key that admits only that tenant's role, so
      an inline policy on another tenant's role cannot reach it (attack 3, the widening route)
- [ ] An eks-gitops admission policy holding Envoy Gateway's proxy labels to its own chain in a
      tenant namespace, on create and on update, in an object's labels and in its pod template:
      a Deployment carrying them only from Envoy Gateway's ServiceAccount, a ReplicaSet only from
      the deployment controller, a Pod only from the ReplicaSet controller, so `gateway-egress`
      selects the gateway's pods alone

## Consequences

- Anyone reading this ADR can rebuild the operator's trust model from scratch.
- New reconciler logic must justify any new IAM permission against this list. Adding a permission means updating this ADR.
- Compromise recovery is documented; the runbook references this section by anchor.
- The "what compromise does NOT get you" half is the load-bearing claim. Don't let new work weaken it.
