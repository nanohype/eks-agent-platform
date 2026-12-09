# terraform/

OpenTofu + Terragrunt for the platform's AWS-side substrate. Sits on top of [`landing-zone`](https://github.com/nanohype/landing-zone) (which provisions the EKS cluster, VPC, baseline IAM, and CMKs).

## Components

Two of these are **account-scoped** — applied once from `live/org/`, never per environment, because
what they own has exactly one instance per account. The rest are per-cluster.

| Component           | Scope   | Owns                                                                                                       |
| ------------------- | ------- | ------------------------------------------------------------------------------------------------------------ |
| `bedrock-account`   | account | Bedrock model-invocation logging: the account+region singleton, its Object Lock S3 destination, the CloudWatch log group and the delivery role. See [its README](components/bedrock-account/) before a first apply — the configuration is a blind put |
| `cost-pipeline`     | account | Athena workgroup + Glue database over landing-zone's CUR 2.0 export, the estimates bucket and table, the invocation-cost publisher, the spend-reconciliation view |
| `cost-access`       | cluster | this cluster's Athena workgroup + the operator's cost-read grant, and the SSM republish the operator reads |
| `agent-egress`      | cluster | VPC interface + gateway endpoints + optional WAF on the model gateway ALB                                  |
| `kill-switch`       | cluster | EventBridge bus + Step Functions state machine for budget-breach detach                                    |
| `eval-runtime`      | cluster | the eval runtime's SSM contract (namespace, reports bucket) + its controller log group; eval runs hold per-Platform roles the operator mints, not one from here |

There is no `model-artifacts` component in this tree. The buckets are owned by landing-zone's
`agent-iam`, which is their sole writer; components here read their ARNs from the per-cluster SSM
contract (`/eks-agent-platform/<cluster>/model-artifacts/*`) rather than from a sibling state.

There is no guardrail component in this tree either. A model route that names no guardrail falls
back to the cluster's baseline guardrail, which is the environment's: landing-zone's
`bedrock-guardrail`, one per environment. landing-zone's `agent-iam` publishes its id and numbered
version at `/eks-agent-platform/<cluster>/agent-iam/guardrail_id` and `guardrail_version`. The
operator reads them at startup, and again on the first gateway pass once five minutes have passed
since its last read. A new version, or a baseline published after the operator started, reaches
every Ready gateway within about nine minutes, with no restart: five until a read is due, up to
two for a gateway's pass to make it, and up to two for each Ready gateway's next pass to take what
it read. A restart reads them at once:
`kubectl --context <cluster> rollout restart deployment -n eks-agent-platform -l app.kubernetes.io/name=operator`.
The baseline fails closed. Once the operator holds one a route can carry, an id and a numbered
version, a read that finds none keeps it: the keys gone or empty, an id with no version, or a
version that is not a number. So no read takes the guardrail off the routes, and withdrawing it on
purpose takes a restart, which starts from what SSM holds. A read that fails keeps the version read
last too. The operator logs each such read and counts it on
`agents_baseline_guardrail_unreadable_total`, by reason (`not_applicable` or `read_failed`), and
[baseline-guardrail.md](../docs/runbooks/baseline-guardrail.md) covers both. An operator that has
never held an applicable baseline serves the routes without one, and each gateway's
`GuardrailUnenforced` condition names them.

## Dependency graph

Every component reads landing-zone's outputs — the cluster VPC / subnet / route-table / security-group IDs and CMK ARNs (as `TF_VAR_*`), and the operator role + tenant baseline from the `agent-iam` SSM contract (`/eks-agent-platform/<cluster>/agent-iam/*`, owned by landing-zone, not this tree). Intra-tree dependencies are minimal:

```
cost-pipeline → bedrock-account   (invocation log group)
cost-access   → cost-pipeline      (database, tables, results bucket, cost key, tenant IAM path)
eval-runtime  → agent-iam          (eval-reports bucket, landing-zone's contract)
```

The cost path runs account-first: `bedrock-account`, then `cost-pipeline`, then each cluster's
`cost-access`. Everything else (`agent-egress`, `kill-switch`) applies
independently.

Every edge here is expressed through SSM rather than a terragrunt `dependency` block. That is
deliberate: terragrunt resolves `dependency` at **parse** time, so a per-cluster leaf pointing at an
account root would fail `init` — not `apply` — whenever that account state was absent, and no
`TF_VAR` gets you out of it.

## Apply order

Each root is applied on its own. **`terragrunt run --all apply` does not order the graph above** —
those edges are SSM reads, not `dependency` blocks, so terragrunt cannot see them and will happily
start `cost-pipeline` before `bedrock-account` has published the log-group name. Apply the account
roots under `live/org/` first, in the order shown, then the per-cluster roots. `agent-iam` is a
landing-zone component applied before any of them; this tree only reads its SSM outputs.

## Wiring `landing-zone` outputs

Across all environments, the landing-zone-supplied infrastructure identifiers — KMS key ARNs, VPC/subnet IDs, route tables, the cluster security group, and the Karpenter node-role name — are passed in as `TF_VAR_*` environment variables by the orchestrator (the leaf `variables.tf` declares them; the `terragrunt.hcl` files don't pin them). For a manual run, `export` them alongside `AWS_ACCOUNT_ID`. Operator-side values — the operator role and tenant baseline — are read in-component from landing-zone's `agent-iam` SSM contract. The operator-minted roles that workloads hold, each Platform's tenant role and eval role, bind to their ServiceAccounts via EKS Pod Identity associations, so no OIDC issuer is consumed here.

## Outputs

Per-cluster components publish their outputs to SSM under the **cluster name** (same key the
operator loads at startup), not the bare environment token:

```
/eks-agent-platform/<cluster>/<component>/<key>
```

The two account-scoped components publish under the `org` token instead, because there is no cluster
whose name they could honestly carry:

```
/eks-agent-platform/org/bedrock-account/invocation_log_group
/eks-agent-platform/org/cost-pipeline/<key>
```

The operator never reads that subtree. Its configuration is one recursive `GetParametersByPath`
sweep rooted at `/eks-agent-platform/<cluster>/`, so an `org/` parameter is invisible to it by
construction — which is why `cost-access` republishes the three account handles the operator needs
under the cluster prefix rather than the operator reaching across.

Consumers:

- **Operator pod** reads, at startup, the keys it decodes under `/eks-agent-platform/<cluster>/`:
  - landing-zone's contract, not this tree's: `agent-iam.operator_role_arn` (its own role),
    `agent-iam.tenant_iam_path`, `agent-iam.tenant_baseline_policy_arn`,
    `agent-iam.tenant_permissions_boundary_arn`, `agent-iam.guardrail_id`,
    `agent-iam.guardrail_version`, `model-artifacts.bucket_name` and, where managed monitoring is on,
    `managed-monitoring.amp_endpoint`;
  - this tree's: `kill-switch.event_bus_name`, the `cost-pipeline.athena_workgroup`,
    `cost-pipeline.athena_database` and `cost-pipeline.cur_table_name` that `cost-access`
    republishes, and `eval-runtime.runner_namespace` and `eval-runtime.eval_reports_bucket`.

  It reads three of them again while it runs: `agent-iam.guardrail_id` and
  `agent-iam.guardrail_version` at most every five minutes, on a gateway's pass, and
  `managed-monitoring.amp_endpoint` at most every five minutes, on an SLOPolicy's pass, until it
  has one.

## Backends

Each component writes to `s3://eks-agent-platform-tfstate-<account-id>-<region>` with native S3 locking (no DynamoDB table — `use_lockfile = true`). Create the bucket per environment before the first `apply`:

`<region>` is `us-east-1` everywhere. The Ventures OU's `guardrail-region-lock` SCP denies non-global actions in every other region, and S3 is not one of its global carve-outs — so a root pinned elsewhere fails at backend init on the state bucket, before any resource is planned. See the region note in `live/root.hcl`.

```bash
aws s3api create-bucket --bucket "eks-agent-platform-tfstate-${ACCOUNT_ID}-us-east-1" \
  --region us-east-1
aws s3api put-bucket-versioning --bucket "eks-agent-platform-tfstate-${ACCOUNT_ID}-us-east-1" \
  --versioning-configuration Status=Enabled
aws s3api put-bucket-encryption --bucket "eks-agent-platform-tfstate-${ACCOUNT_ID}-us-east-1" \
  --server-side-encryption-configuration '{"Rules":[{"ApplyServerSideEncryptionByDefault":{"SSEAlgorithm":"aws:kms"}}]}'
```

## Apply

```bash
task tofu:validate
task tofu:plan CLUSTER=development-platform COMPONENT=kill-switch
task tofu:apply CLUSTER=development-platform COMPONENT=kill-switch

# Or, run-all:
task tofu:apply CLUSTER=development-platform COMPONENT=all
```
