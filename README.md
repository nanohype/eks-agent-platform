# eks-agent-platform

![Kubernetes](https://img.shields.io/badge/Kubernetes-Native-326CE5?logo=kubernetes)
![EKS](https://img.shields.io/badge/AWS-EKS-FF9900?logo=amazonaws)
![Bedrock](https://img.shields.io/badge/AWS-Bedrock-FF9900?logo=amazonaws)
![OpenTofu](https://img.shields.io/badge/OpenTofu-%3E%3D1.11-blue?logo=opentofu)
![ArgoCD](https://img.shields.io/badge/ArgoCD-GitOps-EF7B4D?logo=argo)
![License](https://img.shields.io/badge/License-Apache--2.0-green)

A Kubernetes-native, AWS-native **platform-of-platforms**. Each team's agent workloads are declared as a `Platform` CR; the operator provisions the per-tenant workload namespace, an IAM role scoped to the tenant's KMS key and S3 prefix, model gateway, agent Deployments, KEDA scaling, budget kill-switch, and Argo-Workflows eval pipeline. A `Tenant` sits above one or more Platforms as the cluster-scoped owner, aggregating their budget and readiness. Nine personas (sales-ops, support, finance, ops, founder, eng, marketing, legal, and the `generic` default) are first-class users with their own onboarding playbooks + agentctl scaffolding.

**AI clients / agents start here:** [`AGENTS.md`](AGENTS.md). For the stack-wide view, see the [Platform Reference](https://github.com/nanohype/nanohype/blob/main/docs/platform-reference.md).

Bedrock for model access, [Envoy AI Gateway](https://aigateway.envoyproxy.io/) for the model data plane, Bedrock Custom Model Import for open-weight models.

Sits on top of [landing-zone](https://github.com/nanohype/landing-zone) (Terragrunt org/account/cluster scaffolding) and [eks-gitops](https://github.com/nanohype/eks-gitops) (general-purpose ArgoCD addons).

## 60 seconds — what's here

| Persona                              | Start here                                                                                                                                   |
| ------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------- |
| You're an engineer onboarding a team | [`docs/onboarding/eng.md`](./docs/onboarding/eng.md)                                                                                         |
| You're a non-eng team lead           | pick your role in [`docs/onboarding/`](./docs/onboarding/) — playbooks for sales-ops / support / finance / ops / founder / marketing / legal |
| You're SRE on-call                   | [`docs/runbooks/`](./docs/runbooks/) — alert-driven + scenario-driven                                                                        |
| You want the architecture            | [`docs/architecture/`](./docs/architecture/) — overview + flow diagrams + multi-cluster, plus [`docs/adr/`](./docs/adr/)                     |
| You're picking apart the CRDs        | browsable index at [`docs/crd-reference/`](./docs/crd-reference/) (regenerated from godoc on every `make manifests`)                         |
| You want to see the model in action  | [`examples/blank-tenant/`](./examples/blank-tenant/) — minimum-viable Platform CR set + smoke-test eval                                      |

## Layout

| Layer        | What's in it                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| ------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `terraform/` | OpenTofu/Terragrunt components: `bedrock-account` (the account's Bedrock invocation logging), `cost-access` (a cluster's Athena workgroup + the operator's cost-read grant), `agent-egress` (PrivateLink + WAF), `kill-switch` (EventBridge + Step Functions), `cost-pipeline` (CUR + Athena + Glue Crawler + invocation-cost-publisher Lambda), `eval-runtime` (the eval runtime's SSM contract — namespace, reports bucket — plus its controller log group). The model-artifacts and eval-reports buckets are provisioned by landing-zone's `agent-iam` component (the sole writer of the `/eks-agent-platform/<cluster>/model-artifacts/` SSM contract these components read). |
| `operators/` | Go (kubebuilder v4) — one binary, nine reconcilers (`tenant`, `platform`, `modelgateway`, `agentfleet`, `sandboxpool`, `agentsandbox`, `budget`, `slo`, `eval`), one shared leader-election lease. Owns per-tenant AWS state, reconciled from in-cluster under the operator's own IRSA role. Also ships `agentctl` CLI.                                                                                                                                                                                                                                                                                         |
| `charts/`    | Helm — `operator` (CRDs + Deployment + RBAC; ships its own eval-runtime bundle behind `evalRuntime.*`), `bedrock-egress`, `tenant` (opinionated `Platform` CR scaffold).                                                                                                                                                                                                                                                                                                                                                            |
| `packages/`  | TypeScript — `core` (CRD-mirroring zod schemas, error taxonomy, message vocabulary), `client` (typed cluster client), `pricing` (Bedrock cost table + drift gate), `eval-runner` (the EvalSuite runner image), `gateway-conformance` (asserts a live `ModelGateway` route serves the wire contract it publishes — the only check that sends traffic).                                                                                                                                                                                                            |
| `examples/`  | `blank-tenant` (smoke-test single-agent Platform), `agent-fleet` (two routes, two agents, KEDA SQS scaling).                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `docs/`      | `onboarding/` (per-persona playbooks), `runbooks/` (alert + scenario playbooks), `architecture/` (overview + flow diagrams + multi-cluster), `adr/` (Architecture Decision Records), `crd-reference/` (CRD index).                                                                                                                                                                                                                                                                                                                                             |

## CRDs

Split across three capability groups under the `nanohype.dev` domain (version `v1alpha1`): `platform.nanohype.dev` (Tenant, Platform), `agents.nanohype.dev` (AgentFleet, ModelGateway, AgentSandbox, SandboxPool), `governance.nanohype.dev` (BudgetPolicy, EvalSuite, SLOPolicy). Agents are plain Deployments running the tenant's own image under the tenant's identity.

| Kind           | Scope      | Owns                                                                                                                                            |
| -------------- | ---------- | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| `Tenant`       | Cluster    | Aggregate budget + readiness + suspension across a tenant's Platforms                                                                           |
| `Platform`     | Namespaced | Tenant workload namespace, `tenant-runtime` ServiceAccount, IAM role + Pod Identity association, `tenant-key-access` policy on the tenant's KMS key, bucket-policy statements on the shared bucket's `tenants/<platform>/` prefix, ArgoCD AppProject |
| `ModelGateway` | Namespaced | Envoy AI Gateway route per ModelRoute (Bedrock backend + Guardrail attachment)                                                                  |
| `AgentFleet`   | Namespaced | Deployment per agent (tenant image, tenant identity), KEDA ScaledObject (SQS or CPU), NetworkPolicy                                             |
| `SandboxPool`  | Namespaced | Pull-based pool of always-on Managed Agents sandbox workers, on the dedicated tainted node pool behind a default-deny NetworkPolicy             |
| `AgentSandbox` | Namespaced | Single-use isolated pod for one agent role-session — same hardening as the pool, push-dispatched and run-once                                   |
| `BudgetPolicy` | Namespaced | Hourly Athena CUR aggregation + CloudWatch in-flight estimate; kill-switch event at 120%                                                        |
| `EvalSuite`    | Namespaced | Argo Workflow/CronWorkflow against the fleet; status writeback by the runner template                                                           |
| `SLOPolicy`    | Namespaced | Burn-rate alerting on the Platform's objective; page-tier burn raises a kill-switch event and holds the tenant's rollout                        |

## Quickstart

```bash
# Prereqs: tofu >=1.11, terragrunt, kubectl, helm, argocd CLI, pnpm >=11, go >=1.26
git clone git@github.com:nanohype/eks-agent-platform.git
cd eks-agent-platform
pnpm install
task --list

# Validate everything locally
task ci

# Substrate (per environment)
task tofu:apply CLUSTER=org COMPONENT=cost-pipeline
task tofu:apply CLUSTER=development-platform COMPONENT=kill-switch
task tofu:apply CLUSTER=development-platform COMPONENT=eval-runtime

# Cluster-side delivery (operator + agent addons) lives in eks-gitops —
# addons-agent-operator git-sources charts/operator and injects per-cluster IRSA.

# Onboard a tenant (persona-flexed scaffolding)
agentctl tenant init my-team --persona support --slack '#my-team' \
  | kubectl apply -f -
agentctl tenant get my-team

# …declaring the tenant's stateful substrate and the rest of the vocabulary
# as you scaffold it. A datastore declaration grants access and reports state;
# the resource is provisioned when it reaches landing-zone's tenant-substrate.
agentctl tenant init my-team --persona support \
  --datastore name=tickets,kind=keyValue,partitionKey=ticketId:S \
  --datastore name=work,kind=queue \
  --capability eventBridgeScheduler \
  --secret-read zendesk/api-token \
  --attribution-operator operator@example.com \
  | kubectl apply -f -
```

### Bootstrap note (first-time setup)

The operator chart is pulled from `oci://ghcr.io/nanohype/eks-agent-platform/charts/operator`. On a fresh fork the OCI registry is empty until you cut the first `charts-v*` release tag. Until then:

```bash
helm install operator ./charts/operator \
  -n eks-agent-platform --create-namespace \
  --set serviceAccount.annotations."eks\.amazonaws\.com/role-arn"="$(aws ssm get-parameter --name /eks-agent-platform/development-platform/agent-iam/operator_role_arn --query Parameter.Value --output text)" \
  --set config.environment=dev
```

Or cut a release: `git tag charts-v0.1.0 && git push origin charts-v0.1.0` (triggers `.github/workflows/release.yaml`).

## What happens when a tenant breaches budget

1. `BudgetReconciler` ticks hourly, queries the CUR Athena table + CloudWatch in-flight metric, computes percent-of-budget.
2. At ≥ 120% with `KillSwitchEnabled: true`, the reconciler publishes a `BudgetBreach` event to the kill-switch EventBridge bus.
3. The kill-switch Step Functions state machine detaches the baseline policy from the tenant IAM role AND tags the role with `platform.nanohype.dev/suspended=true`.
4. On its next reconcile (≤60s), the operator's `PlatformReconciler` sees the suspension tag, sets `Platform.status.phase = Suspended`, and `AgentFleetReconciler` tears down the agent Deployments + KEDA ScaledObject so no pods can serve traffic.
5. eks-gitops' `AgentKillSwitchFired` pages from the moment the reconciler records the breach (step 2) until the kill switch is re-armed.
6. Recovery: ops removes the IAM tag; the next reconcile sees the cleared tag and reattaches the baseline, and the fleet scales back up. Then re-arm the kill switch by clearing the BudgetPolicy's `status.killSwitchFiredAt` (see [platform-suspended.md](docs/runbooks/platform-suspended.md#un-suspend-manual-recovery)). The operator sets it and never clears it, so until it is cleared the switch cannot fire again for that policy and `AgentKillSwitchFired` keeps firing.

Full sequence + recovery in [`docs/runbooks/platform-suspended.md`](./docs/runbooks/platform-suspended.md). Threat model: [`docs/adr/0003-threat-model.md`](./docs/adr/0003-threat-model.md).

## Boundaries

This repo **builds the product**: the operator (`charts/operator` — CRDs, Deployment, RBAC, plus the eval-runtime and SLO bundles behind chart toggles) and the per-tenant AWS state (`terraform/`). It is not a deploy catalog.

Cluster delivery lives in [`eks-gitops`](https://github.com/nanohype/eks-gitops):

- `addons-agent-operator` git-sources `charts/operator` and injects the per-cluster operator role and IRSA/OIDC wiring, plus the eval report bucket, from the cluster-Secret annotations `cluster-bootstrap` sets.
- `addons-ai-platform` delivers Envoy AI Gateway.
- `addons-argo-platform` delivers Argo Workflows + Rollouts + Events.

Clusters opt in via the label `eks-agent-platform/enabled=true`.

It also deliberately does **not** own:

- Org, account, network, EKS cluster, baseline IAM → [`landing-zone`](https://github.com/nanohype/landing-zone)
- General-purpose cluster addons (cert-manager, cilium, kyverno, observability stack) → [`eks-gitops`](https://github.com/nanohype/eks-gitops)
- Cluster bootstrap (ArgoCD install, app-of-apps wiring) → `landing-zone` (OpenTofu)

## Contributing

Conventional commits enforced via commitlint. `task ci` runs the full lint + test matrix locally. See [`CONTRIBUTING.md`](./CONTRIBUTING.md).

## License

Apache-2.0.
