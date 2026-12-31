# Runbook — reconcile errors

**Alerts**: eks-gitops' `OperatorReconcilesFailing` and `OperatorReconcileErrorSlowBurn` page; `OperatorReconcileErrorRateHigh`, `OperatorReconcileErrorTicketBurn1d` and `OperatorReconcileErrorTicketBurn3d` open tickets.

## Symptom

The operator's error objective is that 99% of each controller's reconciles succeed over 30 days. Five rules watch it. All but `OperatorReconcileErrorRateHigh` name the controller.

- `OperatorReconcilesFailing` pages for a failure that is going on now. For 26 minutes, the `platform` or the `modelgateway` controller has returned errors while at most one of its reconciles passed in seven minutes, or over 14.4% of the Platforms' reconciles have failed.
- `OperatorReconcileErrorSlowBurn` pages when some Platforms keep failing beside others that pass. For an hour, over 6% of the Platforms' reconciles have failed, measured over both the last 6 hours and the last 30 minutes.
- `OperatorReconcileErrorRateHigh` is a ticket. For 15 minutes, over 5% of all reconciles have failed, every controller counted together. It comes early when AWS calls hang. When they are refused at once it may not open, because the retries soon spread out.
- `OperatorReconcileErrorTicketBurn1d` and `OperatorReconcileErrorTicketBurn3d` are tickets for a slow burn. Over 3% of one controller's reconciles have failed over both a day and 2 hours, or over 1% over both 3 days and 6 hours. They open after 2 hours 15 minutes and 6 hours 15 minutes of that, and need at least five errors in the shorter window.

The operator retries a failing object at growing intervals, and after about 20 minutes only every 17. Between two retries the objects that work can bring every number down, so an alert can resolve while objects still fail.

A Tenant, BudgetPolicy or SLOPolicy that could not be evaluated counts as a pass here: the operator logs the failure and tries again on its next tick. `AgentBudgetSpendUnreadable` and `AgentSLOEvaluationStale` report the last two. For an operator that finishes no reconcile at all, `OperatorReconcilesStopped`, see [operator-down.md](./operator-down.md).

## Diagnose

```bash
# Each object that failed in the last 30 minutes: how often, when last, and why
kubectl -n eks-agent-platform logs -l app.kubernetes.io/name=operator --since=30m --tail=-1 \
  | jq -rRn '[inputs | fromjson? | select(.msg == "Reconciler error")]
      | group_by([.controller, .namespace, .name])[]
      | max_by(.ts) as $last
      | [length, $last.ts, $last.controller, "\($last.namespace)/\($last.name)", $last.error] | @tsv'

# If AWS answered AccessDenied: who changed the operator role in the last day. IAM's events are in us-east-1,
# and the role's name is in SSM: /eks-agent-platform/<cluster>/agent-iam/operator_role_name
aws cloudtrail lookup-events --region us-east-1 \
  --lookup-attributes AttributeKey=ResourceName,AttributeValue=<operator-role-name> \
  --start-time "$(date -u -d '1 day ago' +%FT%TZ)" \
  --query 'Events[?EventName!=`AssumeRoleWithWebIdentity`].[EventTime,EventName,Username]' --output text
```

Go by the log, not by the phase: a Platform whose passes fail can still say `Ready`. An object whose last error is over 20 minutes old has most likely passed since.

- Several Platforms with an AWS error: cause 1 or 2. The error names the call and AWS's answer.
- A ModelGateway that is `Failed`: cause 5. For any other, only the log says why. An AWS call that fails does not fail a ModelGateway, so CloudTrail explains neither.
- A single object: its error says why.

## Likely causes (in order of incidence)

1. **Operator IAM regression** — a recent `terraform apply` on `agent-iam` removed a needed permission. Look for the apply that landed just before the failures began. The operator dashboard in eks-gitops shows when that was, under _Reconcile error rate by controller_. The slow-burn alerts come hours later.
2. **AWS service outage** — IAM, EKS, S3, SSM or EventBridge Scheduler, the services a Platform's pass calls. Check the AWS status page for `us-west-2` (or your region), and for `us-east-1`, where IAM runs.
3. **CRD schema drift** — a recent operator upgrade has a new CRD schema and an existing CR fails validation. The error says the object `is invalid` and names the field.
4. **Tenant role concurrency** — IAM rate-limit per-account on `CreateRole` (default 100/sec). Unlikely unless a tenant onboarding loop is running.
5. **A gateway resource the API server refuses** — a ModelGateway is `Failed`, and its `RoutesReconciled` condition names the resource and the field or value refused. `kubectl get modelgateways -A` lists each gateway's phase. A field the CRD does not define means the installed Envoy Gateway, Envoy AI Gateway or Gateway API is not the release the operator renders for. A value it does not admit is a ModelGateway asking for more than that release holds, such as more than 15 routes against Envoy AI Gateway v1.3.0.

## Mitigate

1. If cause #1 (IAM regression): `terragrunt apply -auto-approve` the previous good `agent-iam` state (or restore the previous role policy via the AWS console).
2. If cause #2 (AWS outage): nothing the operator can do. Notify tenants via #incidents that platform mutations are paused; mutations resume automatically when AWS recovers.
3. If cause #3 (CRD drift): correct the field the error names. If the new schema is wrong, set the operator chart's `targetRevision` back in eks-gitops, which returns the CRDs and the image together. An older image alone does not help, because it is the API server that refuses the object.
4. If cause #5 (a refused gateway resource): move the data plane to the release the operator is built against, which the deploy runbook's B1 checks for, or bring the ModelGateway within what the installed release holds. Do not downgrade the operator for this one. An operator without strict gateway writes stores the resource without the field it refuses here. Its ModelGateway then reports every route guarded while a Converse chat route serves without its guardrail.

## Recover

An object that failed passes on its next retry, up to 17 minutes after the fix. To retry every object at once, restart the operator:

```bash
kubectl -n eks-agent-platform rollout restart deployment -l app.kubernetes.io/name=operator
kubectl -n eks-agent-platform rollout status deployment -l app.kubernetes.io/name=operator
```

Two minutes later, run the log command from Diagnose again. The new pods' logs start at the restart, so every object it lists has failed since. An object whose calls are refused is on the list by then. One whose calls hang may not be, because each such call holds a worker for a minute. So trust a short or empty list only once _Active workers by controller_ on the operator dashboard is back at zero.

Do this before you close a page or a ticket, because an alert that resolves does not show that every object passes:

- `OperatorReconcilesFailing` resolves once two of the controller's reconciles pass within seven minutes and, for Platforms, no more than 14.4% of the last five minutes' failed. While the others wait for their next retry, one Platform that works is enough for that.
- `OperatorReconcileErrorSlowBurn` resolves once no more than 6% of the Platforms' reconciles in the last 30 minutes failed. It also resolves once none of them passed, which `OperatorReconcilesFailing` pages for.
- `OperatorReconcileErrorRateHigh` resolves once no more than 5% of the last five minutes' reconciles failed.
- The two ticket burns look back over 2 and 6 hours, so they can stay open for hours after the fix.

## Postmortem

Required if cause was a tag-and-roll deployment regression. Document:

- which `terragrunt apply` introduced the regression,
- whether the apply went through the staging environment first,
- whether the operator's IAM coverage tests caught it.
