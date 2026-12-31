# Architecture — Overview

## CR hierarchy

`Tenant` is cluster-scoped; everything else lives in the management namespace (`eks-agent-platform` by convention). The operator provisions a per-Platform tenant workload namespace (`tenants-<platform>`) where agent pods + the SA actually run.

```mermaid
flowchart TD
  subgraph cluster["Kubernetes cluster"]
    Tenant["<b>Tenant</b><br/>(cluster-scoped)<br/>name=acme-mesh"]

    subgraph mgmt["namespace: eks-agent-platform"]
      Platform["<b>Platform</b><br/>name=acme-mesh-support"]
      Budget["<b>BudgetPolicy</b><br/>monthlyUsd=1500"]
      Gateway["<b>ModelGateway</b><br/>routes: triage, escalation"]
      Fleet["<b>AgentFleet</b><br/>scaling: SQS depth"]
      Sandbox["<b>SandboxPool</b><br/>self-hosted sandbox"]
      Eval["<b>EvalSuite</b><br/>schedule: 0 6 * * *"]
    end

    subgraph tenantns["namespace: tenants-acme-mesh-support"]
      SA["ServiceAccount<br/>tenant-runtime<br/>(Pod Identity)"]
      NP["NetworkPolicy<br/>egress: agtgw + DNS + OTel"]
      AgentCR["agent Deployment<br/>(tenant image)"]
      Pods["Agent pods<br/>(KEDA-scaled)"]
    end

    subgraph agtgw["namespace: tenants-&lt;platform&gt;"]
      Route["AIGatewayRoute<br/>aigateway.envoyproxy.io"]
    end

    subgraph evalrun["namespace: eval-runner"]
      WT["WorkflowTemplate<br/>eval-runner"]
      AT["AnalysisTemplate<br/>eval-suite-gate"]
    end
  end

  Tenant -. "spec.tenant=acme-mesh" .-> Platform
  Platform -- "spec.budget" --> Budget
  Platform -- "spec.identity" --> SA
  Platform -- "tenant ns + NetworkPolicy" --> NP
  Gateway -- "spec.platformRef" --> Platform
  Gateway -- "emits per route" --> Route
  Fleet -- "spec.platformRef" --> Platform
  Fleet -- "emits per agent" --> AgentCR
  Sandbox -- "spec.platformRef" --> Platform
  AgentCR --> Pods
  Eval -- "spec.platformRef + agentFleetRef" --> Fleet
  Eval -- "emits CronWorkflow ref" --> WT
```

A `ModelGateway`, `AgentFleet`, `SandboxPool` or `AgentSandbox` belongs to one Platform for its lifetime: the API server refuses a change to `spec.platformRef`. To move one, or to correct a mistyped name, delete it and create it again.

## AWS-side resources per Platform

```mermaid
flowchart LR
  Platform["<b>Platform CR</b>"] --> PR["PlatformReconciler"]

  PR --> Ns["tenant ns + quotas<br/>+ LimitRange + NetworkPolicy<br/>+ AppProject"]
  PR --> IAM["IAM role<br/>&lt;cluster&gt;-&lt;platform&gt;-tenant<br/>+ baseline policy"]
  PR --> KMS["tenant-key-access policy<br/>on the tenant's OWN CMK"]
  PR --> S3["S3 bucket policy<br/>tenants/&lt;platform&gt;/* — the tenant boundary"]

  IAM -. "trust" .- EKSPI["EKS Pod Identity<br/>pods.eks.amazonaws.com"]
  KMS -. "one ARN, not a pattern" .- TenantKey["per-tenant CMK<br/>(tenant-substrate)"]
  S3 -. "writes" .- Artifacts["artifacts bucket<br/>(model-artifacts)"]
```

## End-to-end invocation path

```mermaid
sequenceDiagram
  participant Pod as Tenant agent pod
  participant SA as Pod Identity creds
  participant AGW as gateway
  participant BR as AWS Bedrock
  participant CW as CloudWatch Logs
  participant Lambda as invocation-cost-publisher
  participant CWM as agents/Bedrock metric

  Pod->>SA: assume role
  Pod->>AGW: POST /v1/messages route=primary
  AGW->>BR: InvokeModel (per-route Guardrail attached)
  BR->>CW: invocation log (modelId, tokens, identity)
  CW->>Lambda: subscription filter
  Lambda->>CWM: PutMetricData EstimatedInvocationCostUsd<br/>{PlatformId}
  BR-->>AGW: response
  AGW-->>Pod: response
```

## Reconciler responsibilities

| Reconciler     | Watches                                               | Emits / mutates                                                                                                 | Re-queue cadence                                                 |
| -------------- | ----------------------------------------------------- | --------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------- |
| `tenant`       | Tenant + Platform + BudgetPolicy events (via Watches) | Tenant.status aggregate                                                                                         | 5m fallback                                                      |
| `platform`     | Platform                                              | tenant ns, quotas, NetworkPolicy, AppProject, tenant IAM role, `tenant-key-access` policy, S3 bucket policy statements; Pod Identity associations binding `tenant-runtime` and the gateway's `<platform>-gateway` ServiceAccount to the tenant role; eval ServiceAccount, eval IAM role and the Pod Identity association binding them | 60s when IAM wired (drift detection for kill-switch tag)         |
| `gateway`      | ModelGateway                                          | Envoy AI Gateway route set per ModelRoute; Ready only once Envoy Gateway reports the Gateway Programmed and every Ready Envoy pod carries a ready `ai-gateway-extproc` (read uncached, no Pod informer) | 30s when Pending (waiting on Envoy AI Gateway CRDs / Platform Ready / gateway identity binding); 15s when Provisioning (Gateway applied, not yet Programmed); 5s when Programmed but an Envoy pod cannot sign yet; 2m recheck when Ready |
| `runtime`      | AgentFleet                                            | tenant SA, fleet NetworkPolicy, a Deployment per agent (tenant image), KEDA ScaledObject + TriggerAuthentication | 30s when Pending                                                 |
| `sandbox`      | SandboxPool                                           | worker Deployment, default-deny NetworkPolicy, metrics bridge + KEDA ScaledObject (when `apiKeySecret` set)     | 30s when Pending                                                 |
| `agentsandbox` | AgentSandbox                                          | hardened single-use session Pod + default-deny NetworkPolicy in the tenant namespace; TTL garbage-collection    | 15s while Pending/Running                                        |
| `budget`       | BudgetPolicy                                          | status.{currentSpend, percentOfBudget, lastReconciled}, EventBridge breach event at 120%                        | configurable (1h prod, 5m dev)                                   |
| `eval`         | EvalSuite + Platform events (via Watches)             | Argo Workflow / CronWorkflow with workflowTemplateRef=eval-runner, run under the Platform's eval ServiceAccount; a Pending suite's CronWorkflow suspended | 30s when Pending                                                 |

## Where state lives

| State                            | Source of truth                                                                                                                |
| -------------------------------- | ------------------------------------------------------------------------------------------------------------------------------ |
| Per-tenant access control        | IAM role tags (operator reads `platform.nanohype.dev/suspended`)                                                               |
| Per-tenant data encryption scope | the tenant's own CMK ARN, named in the operator-written `tenant-key-access` IAM policy                                          |
| Per-tenant S3 isolation          | bucket policy statements with `s3:prefix` condition                                                                            |
| Per-tenant Bedrock spend         | CUR Athena table (`resource_tags_user_platformid`) + in-flight CloudWatch metric (`agents/Bedrock:EstimatedInvocationCostUsd`) |
| Per-fleet scaling target         | KEDA ScaledObject (`aws-sqs-queue` when QueueURL set, else CPU)                                                                |
| Per-suite eval result            | EvalSuite.status (written by eval-runner Workflow via kubectl patch)                                                           |
