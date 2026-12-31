# Runbook — operator down

**Alerts**: eks-gitops' `OperatorMetricsAbsent` and `OperatorReconcilesStopped`, both pages.

## Symptom

- `OperatorMetricsAbsent`: `absent(controller_runtime_reconcile_total{namespace="eks-agent-platform"})` for 5 minutes. Only the replica holding the leader-election lease runs the controllers and exports the reconcile counter, so the series is gone when the deployment is down, when no replica holds the lease, when the operator waits for its SSM configuration, or when nothing scrapes it.
- `OperatorReconcilesStopped`: the counter is there and does not move. No controller has finished a reconcile for 30 minutes, or since the operator started, and the page follows ten minutes later. An idle operator does not look like this, because it reconciles each Tenant every five minutes. Until a reconcile finishes, nothing is provisioned, suspended or checked against its budget.

## Diagnose

```bash
# Are pods running?
kubectl -n eks-agent-platform get pods -l app.kubernetes.io/name=operator -o wide

# Who is the current leader?
kubectl -n eks-agent-platform get lease eks-agent-platform.nanohype.dev -o yaml

# Recent events
kubectl -n eks-agent-platform get events --sort-by=.lastTimestamp | tail -20

# Pod logs (last 100 lines per pod)
for p in $(kubectl -n eks-agent-platform get pods -l app.kubernetes.io/name=operator -o name); do
  echo "=== $p ==="
  kubectl -n eks-agent-platform logs "$p" --tail=100
done

# OperatorReconcilesStopped: the last reconciles that passed. A Tenant logs one every five minutes
kubectl -n eks-agent-platform logs -l app.kubernetes.io/name=operator --tail=-1 \
  | jq -rR 'fromjson? | select(.msg == "reconcile complete") | [.ts, .controller, .name] | @tsv' | sort | tail -5

# Is there anything to reconcile?
kubectl get tenants
kubectl get platforms -A
```

## Likely causes

1. **OOMKilled** — the operator hit its memory limit. Check `kubectl get pods` for `OOMKilled` state. Bump `resources.limits.memory` in the operator chart values.
2. **CrashLoopBackOff** — startup failure. `kubectl -n eks-agent-platform logs <pod> --previous` gives the reason: in its first line for an invalid flag, and in its last line for a missing cluster name or a CRD that is not installed. With a CRD missing, the operator works for two minutes and then exits, naming the kind.
3. **Running, but not Ready** — the operator cannot read its configuration in SSM, or a key is missing there. It starts no controller. Its log says `waiting for the operator substrate`, and after 15 minutes `operator substrate still absent`, each with what is missing.
4. **Leader election lease wedged** — rare; manually delete the lease to force re-election: `kubectl -n eks-agent-platform delete lease eks-agent-platform.nanohype.dev`.
5. **Workers stuck** (`OperatorReconcilesStopped`) — every worker waits on a call that does not return. On eks-gitops' operator dashboard, _Active workers by controller_ stays up and _Workqueue depth by queue_ does not fall.
6. **Nothing to reconcile** (`OperatorReconcilesStopped`) — a new cluster where the catalog's Tenant and Platform have not been applied.

## Mitigate

1. If OOMKilled, raise `resources.limits.memory` in eks-gitops' `addons/ai-platform/operator` values. The sync rolls the pods.
2. If CrashLoop, fix what the log names and let the deployment converge. For a missing CRD, sync the `eks-agent-platform-operator` Application. Where Helm is used, apply `charts/operator/crds/` by hand, because Helm does not update CRDs on an upgrade.
3. If the operator waits for its configuration, restore its role's access to SSM, or apply landing-zone's `agent-iam`, which publishes every key it waits for. The operator then goes on by itself. Restart it after a change to the role-arn annotation on its ServiceAccount, and after this repository's `terraform/` is applied while it runs, because it reads the keys from there only once.
4. If lease wedged, delete it as above. Replicas re-elect within 15s.
5. If workers are stuck, save the leader's log, which goes with its pod, and restart: `kubectl -n eks-agent-platform rollout restart deployment -l app.kubernetes.io/name=operator`.
6. If there is nothing to reconcile, apply the catalog's Tenant and Platform.

## Recover

The reconcile counter returns once a healthy replica takes leadership and starts its controllers. `OperatorMetricsAbsent` resolves when the series is back, and `OperatorReconcilesStopped` when a reconcile finishes.

## Postmortem

Required for any outage > 15 minutes. Capture:

- root cause (OOM / cert / wedged lease / other),
- whether the staging deployment showed the same symptom (and why CI didn't catch it if not),
- what monitoring would have given a 30-minute heads-up — file as a new dashboard item.
