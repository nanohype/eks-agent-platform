# Runbooks

Operational playbooks for the eks-agent-platform. The alert-triggered ones are linked by `runbook_url` from the Grafana-managed alert rules in `eks-gitops/dashboards/agent-platform/alerting/`, or will be once a planned rule lands, so a page links directly to the relevant doc. (The catalog installs the prometheus-operator CRDs and no ruler, so a chart-shipped `PrometheusRule` would be applied everywhere and evaluated nowhere — alert rules belong in eks-gitops, not in this repo's charts.)

## Alert-triggered

The catalog routes on severity alone: a `page` or a `ticket`. A rule marked planned is one eks-gitops has proposed and not yet decided or defined, so nothing fires for it until it lands.

| Runbook                                          | Catalog rule in eks-gitops                                                                                   | Severity |
| ------------------------------------------------ | ------------------------------------------------------------------------------------------------------------ | -------- |
| [reconcile-latency.md](./reconcile-latency.md)   | `OperatorReconcileLatencyFastBurn`, `OperatorReconcileLatencySlowBurn`                                       | page     |
| [reconcile-latency.md](./reconcile-latency.md)   | `OperatorReconcileLatencyTicketBurn1d`, `OperatorReconcileLatencyTicketBurn3d`                               | ticket   |
| [reconcile-errors.md](./reconcile-errors.md)     | `OperatorReconcilesFailing`, `OperatorReconcileErrorSlowBurn`                                                | page     |
| [reconcile-errors.md](./reconcile-errors.md)     | `OperatorReconcileErrorRateHigh`, `OperatorReconcileErrorTicketBurn1d`, `OperatorReconcileErrorTicketBurn3d` | ticket   |
| [operator-down.md](./operator-down.md)           | `OperatorMetricsAbsent`, `OperatorReconcilesStopped`                                                         | page     |
| [slo-burn-rate-hold.md](./slo-burn-rate-hold.md) | `AgentSLOHoldUnobserved`                                                                                     | page     |
| [slo-burn-rate-hold.md](./slo-burn-rate-hold.md) | `AgentSLOEvaluationStale`                                                                                    | ticket   |
| [baseline-guardrail.md](./baseline-guardrail.md) | `AgentBaselineGuardrailUnreadable`                                                                           | ticket   |
| [kill-switch-fired.md](./kill-switch-fired.md)   | `AgentKillSwitchUnrouted`, planned in eks-gitops                                                             | page     |
| [budget-stale.md](./budget-stale.md)             | `AgentBudgetEvaluationStale`, planned in eks-gitops                                                          | ticket   |
| [vcluster-down.md](./vcluster-down.md)           | `AgentVClusterNotReady`, planned in eks-gitops                                                               | ticket   |

## Scenario-triggered (no automated page)

| Runbook                                                      | When                                                                                                                                                |
| ------------------------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| [kill-switch-fired.md](./kill-switch-fired.md)               | A tenant calls in panic that their agents stopped working.                                                                                          |
| [platform-suspended.md](./platform-suspended.md)             | A Platform is `Suspended`. No rule of its own: eks-gitops' `AgentKillSwitchFired` pages from the breach until re-arm and links eks-gitops' runbook. |
| [iam-compromise.md](./iam-compromise.md)                     | Suspected operator-role compromise; revoke and audit.                                                                                               |
| [cluster-failover.md](./cluster-failover.md)                 | Primary EKS cluster unreachable; promote standby.                                                                                                   |
| [cross-region-fallback.md](./cross-region-fallback.md)       | A Bedrock region degrades or quotas exhaust.                                                                                                        |
| [baseline-guardrail.md](./baseline-guardrail.md)             | A new version of the environment's guardrail has not reached the gateways.                                                                          |
| [deploy-end-to-end.md](./deploy-end-to-end.md)               | Stand up the platform from scratch (local kx or real EKS); or tear it down.                                                                         |
| [import-open-weight-model.md](./import-open-weight-model.md) | Bring an open-weight model onto the platform via Bedrock Custom Model Import and route a tenant to it.                                              |

## Architecture references

- [multi-cluster.md](../architecture/multi-cluster.md) — hub-and-spoke ArgoCD topology, per-cluster vs cluster-wide ApplicationSets, failover semantics.
