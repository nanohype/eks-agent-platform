# Runbook — the baseline guardrail is not reaching the gateways

**Alert**: none yet. `agents_baseline_guardrail_unreadable_total` is the series an alert would
read, and zero is its healthy value.

## Symptom

landing-zone's `agent-iam` published a new version of the environment's guardrail, and ten minutes
later a gateway's routes still carry the old one. Or `agents_baseline_guardrail_unreadable_total`
is rising.

The operator reads `/eks-agent-platform/<cluster>/agent-iam/guardrail_id` and `guardrail_version`
at startup, and again on the first gateway pass once five minutes have passed since its last read.
Each Ready gateway takes what it read on its next pass, so a new version reaches every Ready gateway
within about nine minutes.

## Diagnose

```bash
# What SSM holds
aws ssm get-parameters \
  --names /eks-agent-platform/<cluster>/agent-iam/guardrail_id \
          /eks-agent-platform/<cluster>/agent-iam/guardrail_version \
  --query 'Parameters[].[Name,Value]' --output text

# What the operator read, and any read that failed
kubectl --context <cluster> -n eks-agent-platform logs -l app.kubernetes.io/name=operator --tail=1000 \
  | grep "baseline guardrail"

# What the routes carry: headers on an anthropic-family route, the body's guardrailConfig on any other
kubectl --context <cluster> get aigatewayroutes -A -o yaml | grep -iE -A1 'guardrail(identifier|version)'
```

Each read that finds a new baseline logs `the cluster's baseline guardrail changed`, with the id and
version it found and the ones before. A read that fails logs `could not read the cluster's baseline
guardrail` with its error, and counts on `agents_baseline_guardrail_unreadable_total`.

## Likely causes

1. **The read fails.** The logged error names the cause. An `AccessDeniedException` means the
   operator role's SSM read no longer covers the cluster's prefix; landing-zone's `agent-iam` grants
   it (Sid `SSMRead`). A `ThrottlingException` or a timeout clears on a later read. Until a read
   succeeds, every gateway keeps the guardrail read last.
2. **No gateway is reconciling.** The read happens on a gateway's pass, so a ModelGateway controller
   that has stopped reads nothing: see [reconcile-errors.md](./reconcile-errors.md) and
   [operator-down.md](./operator-down.md).
3. **The version went somewhere the operator does not read.** It reads only its own cluster's
   prefix. A key that is not published there reads as empty: the routes then carry no baseline, and
   each gateway's `GuardrailUnenforced` condition names them.

## Mitigate

Fix the cause. The next read takes the new version, with no restart. To read it at once, restart the
operator:

```bash
kubectl --context <cluster> rollout restart deployment -n eks-agent-platform -l app.kubernetes.io/name=operator
```

## Verify

The operator logs `the cluster's baseline guardrail changed` with the new version,
`agents_baseline_guardrail_unreadable_total` stops rising, and the routes carry the new version.
