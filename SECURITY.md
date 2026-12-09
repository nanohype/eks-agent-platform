# Security Policy

## Reporting a vulnerability

Report a vulnerability privately through GitHub: on the repository's **Security** tab, choose **Report a vulnerability**, or open <https://github.com/nanohype/eks-agent-platform/security/advisories/new>. Only you and the maintainers can see the report. Do not open public issues for security reports.

Acknowledgement target: within 72 hours. Triage target: within 5 business days.

## Security posture

This platform is a tenancy substrate. Its security model assumes:

- The hosting EKS cluster is provisioned by `landing-zone` with CIS EKS baseline enforced.
- ArgoCD is deployed by `landing-zone` (OpenTofu) with SSO-only access.
- `eks-gitops` enforces Pod Security Standards `restricted` and Kyverno verify-images policies.

### Tenant isolation

Two workload-isolation tiers, dialed per Platform by `spec.isolation` and immutable after create. Both share the same host-side containment; the second adds an API boundary. Full model: [`docs/architecture/tenant-isolation-tiers.md`](docs/architecture/tenant-isolation-tiers.md).

- **`namespace` (default)** — namespace-per-Platform with `ResourceQuota` + `LimitRange` + PSS-`restricted` + default-deny `NetworkPolicy`/Cilium egress, an ArgoCD `AppProject` scoped to the Platform's namespace and source repos, whose Applications may not create the gateway's kinds or a Cilium kind, and a per-Platform IAM role bound to the `tenant-runtime` ServiceAccount by an EKS Pod Identity association, under a constrained IAM path (`/eks-agent-platform/tenants/`). Tenant workloads share the host API server; isolation is namespace RBAC + network policy.
- **`vcluster`** — the same host-side containment **plus** a per-Platform virtual cluster, so tenant code that holds a Kubernetes API token talks to its own API server, not the host's. This is **API-server-level** isolation — a control the namespace tier's RBAC/network policy do not provide, because they mediate access to the host API rather than removing it from view. It is **not** kernel or node isolation: synced pods run on the same nodes and kernel as every other tenant's, so a container escape is exactly as available as in the namespace tier. Kernel/compute isolation is an orthogonal dial — the tainted `AgentSandbox` node pool, or a dedicated cluster. The operator declares the vcluster as an ArgoCD `Application` (ArgoCD is a hard prerequisite; the tier fails closed if it is absent, never silently downgrading), the host quota/PSS/NetworkPolicy bound the vcluster's control-plane pod, its syncer, and every pod the syncer lands from outside, and the syncer's own ServiceAccount carries **no** Pod Identity association, so a compromised syncer has no AWS reach. Design of record: [ADR 0008](docs/adr/0008-vcluster-isolation-tier.md).

### Identity

- No long-lived credentials anywhere. Tenant pods get credentials from the EKS Pod Identity agent; the operator itself runs with an IRSA role, scoped to the tenant IAM path + Bedrock policy attach/detach. It makes no KMS API call at all — the tenant's key access is an IAM policy the operator writes, not a grant it issues.
- A tenant's Argo CD Applications sync as their Platform's `argocd-sync` ServiceAccount once Argo CD's sync impersonation is on, bound to what a tenant chart may write (`charts/operator/README.md`, "Tenant sync identity"). Kubernetes' escalation check then holds every Role and RoleBinding a tenant ships within those grants, so a tenant cannot bind itself more of its namespace than they allow.
  - On the namespace tier those grants hold no way into another pod: no exec, attach, port-forward or Pod update.
  - On the vcluster tier the same grants hold. The operator's vcluster Application syncs through an Argo CD project of its own, as an identity bound to the vcluster chart's objects and its host Role, exec on pods among them. No tenant Application syncs as it.
  - A tenant whose Applications sync through a shared project, as the default ApplicationSet path does through landing-zone's `platform`, holds what that project names for its namespace (`docs/runbooks/deploy-end-to-end.md`, B2b).
- Tool credentials projected into agent pods via External Secrets Operator (already in `eks-gitops`), backed by AWS Secrets Manager. Tools run in the agent's own process, so a tool's credential is scoped to the agent that uses it rather than to a shared tool server.

### Encryption

- **One customer-managed key backs a cluster by default.** landing-zone's `secrets` component mints it and both `data_kms_key_arn` and `logs_kms_key_arn` resolve to it. An environment that wants the log path on its own key sets `separate_logs_key` there: the CloudWatch Logs and Bedrock grants **move** onto a second CMK, and the platform reads the same two variables either way. Shared is the default because the separation is only worth a second key where the log reader and the data reader are different people — where they are the same one, two keys buy nothing and cost rotation, audit and money.
- **Each tenant gets its own CMK for its own data.** `tenant-substrate` mints one per Platform, and the operator grants the tenant role use of exactly that ARN — `GenerateDataKey`, `Decrypt`, `DescribeKey`, resource-scoped to the single key, with no key-management verbs. Granting on a name pattern would reach every tenant's key, so the policy names one ARN and a Platform whose key does not exist yet gets no policy rather than a wildcard.
- **The shared model-artifacts bucket is the exception, and its tenant boundary is IAM, not cryptography.** The operator writes a per-tenant bucket-policy statement scoped to `tenants/<platform>/*`, and that statement is the whole separation: nothing else in the account grants a tenant role object access to that bucket, so a read of another tenant's prefix is an implicit deny at S3 before KMS is ever consulted. The KMS layer contributes no tenant-vs-tenant discrimination there — every tenant role holds the same `kms:Decrypt` on the platform key through the baseline policy, conditioned only on `kms:ViaService = s3`, and S3's SSE-KMS encryption context is `aws:s3:arn`, which with an S3 Bucket Key enabled is the *bucket* ARN and therefore identical for every tenant. Read the prefix policy as the control, not as one of two.
- S3 buckets enforce SSE-KMS, with one exception worth naming rather than discovering: the server-access-log destination buckets are SSE-S3, because S3 does not support SSE-KMS for that delivery path.
- CloudWatch log groups are encrypted with whichever key `logs_kms_key_arn` resolves to.

### Egress

- VPC endpoints for `bedrock-runtime`, `sts`, `s3`, `secretsmanager`, `logs`, `monitoring`.
- WAF on the public-facing model gateway listener.
- Bedrock invocation logging written to a tamper-evident S3 bucket with Object Lock (governance mode by default, compliance mode for regulated tenants).

### Supply chain

- The `operator`, `sandbox-worker` and `eval-runner` images are signed by digest with cosign keyless OIDC from `.github/workflows/release.yaml` on a component tag, and carry an SPDX SBOM attestation generated by syft. Signature and attestation are Sigstore bundles attached to the image digest as OCI referrers.
- Admission reads both through the `verify-images` ImageValidatingPolicy defined in `eks-gitops/policies/kyverno/supply-chain`, which lands in eks-gitops together with the Kyverno 3.9.2 chart it runs on. It matches every `ghcr.io/nanohype/*` image in a pod's containers, init containers and ephemeral containers, in every namespace except `kube-system`, `kube-public`, `kube-node-lease` and `kyverno`. It pins each matched image to the digest it verifies, then requires a keyless signature and an `https://spdx.dev/Document` attestation, both from the issuer `https://token.actions.githubusercontent.com` with a subject matching `^https://github\.com/nanohype/[^/]+/\.github/workflows/release\.ya?ml@refs/tags/.+$`, so an image signed from a branch, from another workflow or by hand fails. Staging and production deny a pod whose image fails (`validationActions: [Deny]`); development admits it and records the failure in a PolicyReport (`[Audit]`).
- Before a release tags or signs an image digest, `.github/actions/image-scan` scans each platform of it with trivy and fails on any CRITICAL vulnerability with a published fix that the image does not acknowledge, the bar eks-gitops sets for every image its charts render. `ci.yaml` runs the same scan on each platform it builds from a pull request that changes the image. An acknowledgement is an entry in a trivy ignore file beside the image, such as `sandbox-worker/.trivyignore.yaml`, carrying its reason and an `expired_at` date, and the scan fails on an entry the image it scanned does not carry.
- The `@nanohype/eks-agent-core`, `@nanohype/eks-agent-pricing` and `@nanohype/eks-agent-client` packages are published to npm from `.github/workflows/release.yaml` on an `sdk-v` tag, in the `npm-publish` environment, with npm provenance. pnpm publishes a package by trusted publishing (OIDC) when the package names that workflow and environment as its trusted publisher, and on `NPM_TOKEN` when it names none. Either way the publish carries a provenance statement, which the registry checks against the package's `repository` field. `scripts/check-npm-packages.py` requires every public workspace package to name this repository and the npm registry on each pull request, and the publish job fails when a tag has nothing new to publish.
- Renovate keeps dependency versions current, and checks `@nanohype/eks-agent-pricing`'s every weekday (`renovate.json`).
- pnpm resolves only releases published at least three days earlier (`minimumReleaseAge` in `pnpm-workspace.yaml`) and rejects a lockfile that pins a younger one, so neither a dependency change nor a Renovate lockfile refresh brings one in. A security fix younger than that is named in `minimumReleaseAgeExclude` in the change that takes it.

To verify a published image yourself (cosign v3 or later):

```sh
IMAGE=ghcr.io/nanohype/eks-agent-platform/operator:<version>
IDENTITY='^https://github\.com/nanohype/eks-agent-platform/\.github/workflows/release\.ya?ml@refs/tags/.+$'

cosign verify \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp "$IDENTITY" "$IMAGE"

cosign verify-attestation --type https://spdx.dev/Document \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp "$IDENTITY" "$IMAGE"
```

### Kill-switch

A `BudgetPolicy` breach at ≥120% publishes a `BudgetBreach` event that an EventBridge rule routes to a Step Functions state machine; the machine detaches the Bedrock-invoke baseline policy from the tenant role and tags it `platform.nanohype.dev/suspended=true`. The Platform reconciler reads that tag, moves the Platform to `Suspended`, and the fleet reconciler tears its agents down to zero. Publishing the event is not treated as success — the budget reconciler effect-verifies the suspension and, if the platform is still not `Suspended` after a grace window, re-fires the breach (bounded backoff) and raises a `KillSwitchUnrouted` condition, which eks-gitops has proposed paging on as `AgentKillSwitchUnrouted`, so a broken suspension path can never latch as a false success. Recovery requires SSO permission-set elevation with MFA + approver; there is no API path back without elevation.

## Known limitations

- Guardrails attach per route through `ModelGateway.spec.routes[].guardrailRef`, falling back to the gateway's `defaultGuardrailRef`, then the cluster's baseline guardrail. That is the environment's guardrail, which landing-zone's `bedrock-guardrail` component creates and its `agent-iam` component publishes under each cluster's prefix as an id and a numbered version. A route runs without a guardrail rather than failing when none resolves. A ref names a numbered version, never the working draft; the gateway reconciler applies no guardrail whose version is not a number. The gateway reconciler sets the resolved `{identifier, version}` where the route's upstream call reads it, and Bedrock enforces it on input and output: as the guardrail headers on an anthropic-family route, whose calls are all InvokeModel, and as the request body's `guardrailConfig` on any other foundation chat route, whose chat calls go through Converse. Both mutations `set` the guardrail, so a caller that names its own has it overwritten rather than honoured.
- Envoy AI Gateway v1.3.0 writes `guardrailConfig` into the body in its extproc, after translating the call for Bedrock, and sends a body it fails to rewrite on unchanged, logging the failure and recording no metric for it, so a Converse chat call can reach Bedrock without the guardrail. The headers an anthropic-family route carries the guardrail in are set without that step. On a Converse chat route, v1.3.0 also applies the body mutation to count_tokens and tokenize calls, which it sends to Bedrock's CountTokens. CountTokens generates nothing and defines no `guardrailConfig` in its request, so Bedrock may refuse such a call for carrying the field. On every guarded anthropic-family route the same extproc step removes the caller's `amazon-bedrock-guardrailConfig` from the body. With it, the caller could tag which input the guardrail evaluates, leaving untagged input unevaluated, and could choose asynchronous stream processing, in which Bedrock masks no sensitive information; per AWS, prompt attacks in input that carries no tags are not filtered. A body the step fails to rewrite reaches Bedrock with the field still in it, under the guardrail the headers name. The step also removes only the first copy of a key, so a body that carries the field twice reaches Bedrock with the second; closing that takes a gateway that removes every copy or refuses a repeated key. A Converse chat call can narrow the guardrail the same way, and the gateway cannot stop it: per AWS, when the messages include `guardContent` blocks the guardrail operates only on those messages, and v1.3.0's body mutation names top-level fields only, while the blocks sit inside the messages. An embeddings route carries no guardrail, because Bedrock applies none to an embedding model and refuses a call that names one. `spec.routes[].task` declares whether a route is a chat or an embeddings route and defaults to chat, so a chat model declared embeddings serves its chat calls without the guardrail. An embedding model left at chat, recognized by the Titan Embeddings, Nova multimodal embeddings or Cohere Embed model or inference profile it calls, carries no guardrail either, and `GuardrailUnenforced` names it as an embedding model left at chat. An imported route carries no guardrail, because Bedrock applies an inline guardrail to foundation models only. The `ModelGateway`'s `GuardrailUnenforced` condition names every route served without a guardrail on every call, and why, including a route whose guardrail names no numbered version. That holds on an Envoy AI Gateway whose `AIGatewayRoute` has the backend reference's `bodyMutation` field, as v1.3.0's does. The operator writes the gateway's resources with strict field validation, so on an AI Gateway without the field the API server refuses the route rather than store it without its body mutations, and the `ModelGateway` goes `Failed`, with `RoutesReconciled` naming the field and `GuardrailUnenforced` Unknown. A route stored before the field went, under a CRD that had it, stays in place and is served without its body mutations: a Converse chat route reaches Bedrock without its guardrail, and a guarded anthropic-family route keeps the caller's `amazon-bedrock-guardrailConfig`. The deploy runbook checks for the field.
- There is no auditor role. landing-zone declares an `Auditor` IAM Identity Center permission set, but it carries no account assignments, so it materializes as no IAM role in any account; its `SecurityAudit` policy grants KMS metadata reads (`Describe*`/`Get*`/`List*`) and no `kms:Decrypt`. The posture where a principal reads operational logs but not platform data needs both the key separation (available per environment via landing-zone's `separate_logs_key`, off by default) and a principal assigned to use it. ADR 0003 tracks it.
- The `vcluster` tier adds API-server-level isolation, not compute isolation — synced pods share the host's nodes and kernel. Pair it with the tainted sandbox node pool when node-level separation is required. It also depends on ArgoCD and a vcluster-internal naming algorithm; the operator discovers the syncer-renamed host ServiceAccount by label and cross-checks it against a byte-identical replica of vcluster's algorithm, so an upstream naming change on upgrade fails loud rather than binding Pod Identity to the wrong name.

## Compliance

This platform does not produce a compliance certification on its own. It exposes the controls needed for:

- **SOC 2 Type II** — audit trail via Bedrock invocation logging + EventBridge archive, encrypted at rest with CMK, access-logged via CloudTrail.
- **HIPAA** — requires a BAA with AWS. The controls a HIPAA workload leans on are the same substrate every Platform gets: CMK encryption at rest, per-tenant isolation, invocation logging, and Guardrails where a route references one.

`Platform.spec.compliance` declares which of these regimes a Platform is in scope for. It is a declaration, not a switch — the operator provisions nothing differently from it. `cloudgov platform audit` reads it and checks the rest of the declaration lines up: a `soc2` Platform must have `killSwitchEnabled` on its BudgetPolicy, and a Platform must declare at least what its owning Tenant declares. Anything stricter than that is a control you configure explicitly.
- **CIS EKS** — baseline enforced upstream by `landing-zone` + `eks-gitops`.
