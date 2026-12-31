# Runbook — reconcile latency

**Alerts**: eks-gitops' `OperatorReconcileLatencyFastBurn` and `OperatorReconcileLatencySlowBurn` page; `OperatorReconcileLatencyTicketBurn1d` and `OperatorReconcileLatencyTicketBurn3d` open tickets.

## Symptom

The operator's latency objective is 99% of reconciles within 1s, across every controller (Platform / ModelGateway / AgentFleet / Budget / Eval / Tenant). The four rules fire on how fast that budget burns, each over a long and a short window: 2% of it in an hour (`FastBurn`), 5% in six hours (`SlowBurn`), and 10% in a day or in three days (the two ticket burns).

## Diagnose

```bash
# Identify which controller
kubectl -n eks-agent-platform logs -l app.kubernetes.io/name=operator --tail=200 | grep "reconcile" | grep -i "took\|latency"

# Check workqueue depth (high depth + high latency = backpressure)
kubectl -n eks-agent-platform port-forward svc/operator-metrics 8080:8080 &
curl -s localhost:8080/metrics | grep -E "workqueue_depth|workqueue_unfinished_work"
```

Each controller has typical bottlenecks:

| Controller     | Likely cause                                                                                                       |
| -------------- | ------------------------------------------------------------------------------------------------------------------ |
| `platform`     | IAM throttling (CreateRole / AttachRolePolicy / PutRolePolicy), S3 bucket-policy writes serialized across tenants  |
| `modelgateway` | Envoy AI Gateway resource create/update latency                                                                             |
| `agentfleet`   | image pull for the tenant's agent Deployment, then KEDA reconciling its ScaledObject                                |
| `budget`       | Athena scan volume — the spend query has no partition predicate, so it reads every projected billing period        |
| `eval`         | Argo Workflows CRD latency                                                                                         |
| `tenant`       | cluster-wide Platform list, which grows with every Platform on the cluster                                         |

## Mitigate

1. If a specific AWS API is throttling (look at the operator logs for `Throttling` / `RequestLimitExceeded`), bump that service's account quota or add a backoff. Athena queries can be rerouted to a higher-capacity workgroup.
2. If workqueue depth is climbing without bound, scale the operator deployment: `kubectl -n eks-agent-platform scale deploy operator --replicas=3` and let leader election re-distribute.
3. If a downstream CRD's controller is slow (Envoy Gateway behind, Argo Workflows controller behind), pause new tenant onboarding until the downstream catches up.

## Recover

p99 should fall below 1s within 1-2 reconcile cycles after the bottleneck clears. Each rule fires only while both of its windows burn, so it resolves once its shorter window recovers. `FastBurn` counts five minutes without a reconcile as burning, so on an idle operator its hour decides.

## Postmortem (optional)

If the latency excursion was caused by a misconfigured tenant (e.g., 50 AgentFleets at once from a single tenant), file a [tenant-onboarding policy issue](../onboarding/README.md) — rate-limit large-batch onboarding in `agentctl`.
