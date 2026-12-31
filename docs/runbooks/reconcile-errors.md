# Runbook — reconcile errors

**Alerts**: eks-gitops' `OperatorReconcilesFailing` and `OperatorReconcileErrorSlowBurn` page; `OperatorReconcileErrorRateHigh`, `OperatorReconcileErrorTicketBurn1d` and `OperatorReconcileErrorTicketBurn3d` open tickets.

## Symptom

The operator's error objective is that 99% of each controller's reconciles succeed over 30 days. Five rules watch it:

- `OperatorReconcilesFailing` pages for a failure that is going on now. For 26 minutes, the `platform` or the `modelgateway` controller has returned errors while at most one of its reconciles passed in seven minutes, or over 14.4% of the Platforms' reconciles have failed.
- `OperatorReconcileErrorSlowBurn` pages when some Platforms keep failing beside others that pass. For an hour, over 6% of the Platforms' reconciles have failed, measured over both the last 6 hours and the last 30 minutes.
- `OperatorReconcileErrorRateHigh` is a ticket and the early sign. For 15 minutes, over 5% of all reconciles have failed, every controller counted together.
- `OperatorReconcileErrorTicketBurn1d` and `OperatorReconcileErrorTicketBurn3d` are tickets for one controller's slow burn: over 3% of its reconciles failed over both a day and 2 hours, or over 1% over both 3 days and 6 hours.

Every alert but `OperatorReconcileErrorRateHigh` names its controller.

The operator retries a failing object at growing intervals, and after about 20 minutes only every 17. So `OperatorReconcileErrorRateHigh` can resolve while the object still fails.

A Tenant, BudgetPolicy or SLOPolicy that could not be evaluated is not in these numbers: the operator logs it and tries again on its next tick. `AgentBudgetSpendUnreadable` and `AgentSLOEvaluationStale` report the last two. For an operator that finishes no reconcile at all, `OperatorReconcilesStopped`, see [operator-down.md](./operator-down.md).

## Diagnose

```bash
# Each object that failed in the last 30 minutes: how often, when last, and why
kubectl -n eks-agent-platform logs -l app.kubernetes.io/name=operator --since=30m --tail=-1 \
  | jq -rRn '[inputs | fromjson? | select(.msg == "Reconciler error")]
      | group_by([.controller, .namespace, .name])[]
      | max_by(.ts) as $last
      | [length, $last.ts, $last.controller, "\($last.namespace)/\($last.name)", $last.error] | @tsv'

# If AWS answered AccessDenied: who changed the operator role in the last day. IAM's events are in us-east-1
aws cloudtrail lookup-events --region us-east-1 \
  --lookup-attributes AttributeKey=ResourceName,AttributeValue=<operator-role-name> \
  --start-time "$(date -u -d '1 day ago' +%FT%TZ)" \
  --query 'Events[?EventName!=`AssumeRoleWithWebIdentity`].[EventTime,EventName,Username]' --output text
```

Go by the log, not by the phase: a Platform whose passes fail keeps the phase it had, `Ready` included.

- Several Platforms with an AWS error: cause 1 or 2. The error names the call and AWS's answer.
- ModelGateways: cause 5. An AWS call that fails does not fail a ModelGateway, so CloudTrail does not explain one.
- A single object: its error says why.

## Likely causes (in order of incidence)

1. **Operator IAM regression** — a recent `terraform apply` on `agent-iam` removed a needed permission. Check the most recent `agent-iam` apply; rollback if it landed in the last hour.
2. **AWS service outage** — IAM, EKS, S3, SSM or EventBridge Scheduler, the services a Platform's pass calls. Check the AWS status page for `us-west-2` (or your region).
3. **CRD schema drift** — a recent operator upgrade has a new CRD schema and an existing CR fails validation. The error says the object `is invalid` and names the field.
4. **Tenant role concurrency** — IAM rate-limit per-account on `CreateRole` (default 100/sec). Unlikely unless a tenant onboarding loop is running.
5. **A gateway resource the API server refuses** — a ModelGateway is `Failed`, and its `RoutesReconciled` condition names the resource and the field or value refused. `kubectl get modelgateways -A` lists each gateway's phase. A field the CRD does not define means the installed Envoy Gateway, Envoy AI Gateway or Gateway API is not the release the operator renders for. A value it does not admit is a ModelGateway asking for more than that release holds, such as more than 15 routes against Envoy AI Gateway v1.3.0.

## Mitigate

1. If cause #1 (IAM regression): `terragrunt apply -auto-approve` the previous good `agent-iam` state (or restore the previous role policy via the AWS console).
2. If cause #2 (AWS outage): nothing the operator can do. Notify tenants via #incidents that platform mutations are paused; mutations resume automatically when AWS recovers.
3. If cause #3 (CRD drift): identify the failing CR via the operator logs and downgrade the operator deployment image to the prior version.
4. If cause #5 (a refused gateway resource): move the data plane to the release the operator is built against, which the deploy runbook's B1 checks for, or bring the ModelGateway within what the installed release holds. Do not downgrade the operator for this one. An operator without strict gateway writes stores the resource without the field it refuses here. Its ModelGateway then reports every route guarded while a Converse chat route serves without its guardrail.

## Recover

An object that failed passes on its next retry, up to 17 minutes after the fix. To retry every object at once, restart the operator:

```bash
kubectl -n eks-agent-platform rollout restart deployment -l app.kubernetes.io/name=operator
```

- `OperatorReconcilesFailing` resolves once two of the controller's reconciles pass within seven minutes and no more than 14.4% of the Platforms' fail.
- `OperatorReconcileErrorSlowBurn` resolves once no more than 6% of the last 30 minutes' reconciles failed.
- The two ticket burns look back over 2 and 6 hours, so they can stay open for hours after the fix.
- `OperatorReconcileErrorRateHigh` resolves once no more than 5% of the last five minutes' reconciles failed. Check the log before you close its ticket.

## Postmortem

Required if cause was a tag-and-roll deployment regression. Document:

- which `terragrunt apply` introduced the regression,
- whether the apply went through the staging environment first,
- whether the operator's IAM coverage tests caught it.
