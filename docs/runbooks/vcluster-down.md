# Runbook — vcluster down

**Alert**: `AgentVClusterNotReady`, a ticket, planned in eks-gitops. A ticket, not a page: host containment and running synced pods are intact while a vcluster is down.

## Symptom

`kube_customresource_condition{customresource_kind="Platform",condition_type="VClusterReady",condition_status="False"}` present for 15 minutes. The catalog's kube-state-metrics projects each condition with its status as a label and takes the value from that status, 1 for True and 0 for False, so this series reads 0: the query selects it by its label, and its presence is the symptom. Compared with `== 1`, it never matches. A `Platform` with `spec.isolation: vcluster` has had its virtual cluster unavailable long enough that it is past normal bring-up.

`VClusterReady=False` is normal and transient during install (the vcluster chart deploys, the tenant ServiceAccount syncs to the host) and clears within a few minutes. A sustained 15m means the control plane is down or the tier is failing closed.

## What is and isn't affected

- **Unaffected**: host-side Platform provisioning of the namespace, `ResourceQuota`, `LimitRange` and `NetworkPolicy` runs before the vcluster step and keeps succeeding. The tenant IAM role and its policies and the bucket-policy statements stay in place: their reconcile runs after the vcluster step and waits for the vcluster to recover, but nothing it already wrote is removed. Already-running synced pods on the host **keep running** — a control-plane blip does not evict the data plane.
- **Affected**: new workload reconciles _into_ the vcluster (AgentFleet agent Deployments, AgentSandbox pods, KEDA scalers) error and requeue with backoff until the vcluster recovers. The Pod Identity binding for the synced ServiceAccount is not (re)created until the SA is back.

## Diagnose

```bash
# Which Platform? Read the alert's $labels.name. Then find its tenant namespace:
kubectl get platform <name> -A -o jsonpath='{.status.namespace}{"\n"}'
NS=tenants-<name>

# 1. Check the VClusterReady condition reason — it names the failure mode.
kubectl get platform <name> -A -o jsonpath='{range .status.conditions[?(@.type=="VClusterReady")]}{.reason}: {.message}{"\n"}{end}'

# 2. Is the vcluster control-plane pod up?
kubectl -n "$NS" get statefulset,pod -l app=vcluster
kubectl -n "$NS" logs sts/vcluster --tail=100 -c syncer 2>/dev/null || \
  kubectl -n "$NS" logs -l app=vcluster --tail=100

# 3. Is the ArgoCD Application healthy/synced?
kubectl -n argocd get application <name>-vcluster -o jsonpath='{.status.sync.status} / {.status.health.status}{"\n"}'

# 4. Did the tenant SA sync to the host? (the Pod Identity target)
kubectl -n "$NS" get serviceaccount -l vcluster.loft.sh/managed-by=vcluster
```

## Likely causes

1. **`ArgoCDRequired`** (condition reason) — ArgoCD is not installed on this cluster. The vcluster tier fails closed by design; it cannot install the vcluster without ArgoCD. Either install ArgoCD (`eks-gitops` addon) or move the tenant back to `isolation: namespace` (re-create the Platform — the field is immutable).
2. **vcluster control-plane pod down** — OOMKilled or evicted. Check `kubectl -n "$NS" get pod` for the vcluster StatefulSet pod's state and the host `ResourceQuota` (`kubectl -n "$NS" describe resourcequota tenant-default`) — the tenant quota caps the vcluster's resource use, so a too-tight quota can starve it.
3. **ArgoCD Application OutOfSync/Degraded** — the vcluster chart failed to render or install (bad `vcluster.chart.version`, a values error, or the KEDA init-chart failing inside the vcluster). Read the Application's conditions and the vcluster syncer logs.
4. **Naming mismatch** (condition message names the discovered vs computed SA) — a vcluster upgrade changed its host-name algorithm. The operator refuses to bind Pod Identity to the wrong name. Pin `vcluster.chart.version` back to the known-good line and reconcile `pkg/util/translate.SafeConcatName` in `operators/internal/controller/vcluster_naming.go` against the new upstream before bumping.

## Mitigate

1. **ArgoCDRequired**: install ArgoCD, or (deliberate) re-create the Platform as `isolation: namespace`. There is no in-place tier flip — the field is immutable so a half-migrated Platform can't strand a vcluster.
2. **Control-plane OOM/evicted**: raise the tenant `ResourceQuota` if the vcluster is being starved, then `kubectl -n "$NS" rollout restart statefulset/vcluster`. Synced pods keep running through the restart.
3. **Application OutOfSync**: fix the chart values / version and let ArgoCD resync (`kubectl -n argocd annotate application <name>-vcluster argocd.argoproj.io/refresh=hard`).
4. **Naming mismatch**: roll `vcluster.chart.version` back to the pinned known-good version; do not bump vcluster majors without re-verifying the naming replica (there is a byte-identity unit test — `TestSafeConcatName_ByteIdenticalToUpstream`).

## Recover

Once the vcluster control plane is healthy and the tenant SA has re-synced to the host, the operator's next Platform reconcile flips `VClusterReady=True` and rebinds Pod Identity; queued workload reconciles drain on their backoff. The alert, once eks-gitops defines it, resolves when the condition is no longer False.

## Teardown held

A deleted vcluster-tier `Platform` that stays, its finalizer held, is most often waiting
on one of the teardown's two gates (ADR 0008, Teardown). The operator retries every 10
seconds and logs `vcluster cleanup incomplete; will retry` with the step or gate that
held it. The gates read:

- `host objects labelled vcluster.loft.sh/managed-by=vcluster still present in <ns>`:
  what the syncer created on the host has not gone yet.
- `Argo CD is still uninstalling the vcluster Application argocd/<name>-vcluster`: Argo
  CD's resources finalizer holds the Application until the release is uninstalled.

```bash
kubectl -n eks-agent-platform logs -l app.kubernetes.io/name=operator --tail=500 \
  | grep -E "vcluster cleanup incomplete|impersonate RBAC cleanup failed"
# What lingers on the host
kubectl -n "$NS" get all,serviceaccount,secret,configmap -l vcluster.loft.sh/managed-by=vcluster
# The Application: deleting, held by Argo CD's finalizer, and Argo CD's reason
kubectl -n argocd get application <name>-vcluster \
  -o jsonpath='{.metadata.deletionTimestamp} {.metadata.finalizers}{"\n"}{range .status.conditions[*]}{.type}: {.message}{"\n"}{end}'
# The project Argo CD uninstalls through, the identity it names, and that identity's binding
kubectl -n argocd get appproject "$NS-vcluster" -o jsonpath='{.spec.destinationServiceAccounts}{"\n"}'
kubectl -n "$NS" get rolebinding argocd-vcluster-sync -o jsonpath='{.roleRef.name} {.subjects}{"\n"}'
```

1. **Argo CD is not running.** Nothing finalizes the Application, and nothing updates its
   conditions. Restore Argo CD's application controller (eks-gitops); the teardown
   resumes on its own.
2. **A `DeletionError` condition.** Argo CD tried to uninstall and was refused. While
   the Application is there, every teardown pass writes the vcluster project
   (`$NS-vcluster`), its identity `argocd-vcluster-sync` and that identity's binding
   again before it deletes the Application, so a refusal that persists has another
   cause; its message names it. If an AppProject the operator did not write holds the
   vcluster project's name, the Platform carries an `AppProjectNotOwned` Warning event,
   and the teardown holds until that project goes. To uninstall by hand instead, delete
   the objects the Application lists
   (`kubectl -n argocd get application <name>-vcluster -o jsonpath='{range .status.resources[*]}{.kind}/{.name}{"\n"}{end}'`)
   from `$NS`, confirm none remain, then remove the Application's finalizer
   (`kubectl -n argocd patch application <name>-vcluster --type json -p '[{"op":"remove","path":"/metadata/finalizers"}]'`).
3. **Host objects linger.** The chart makes the vcluster's Service the owner of each
   object its syncer creates, so the garbage collector removes them with it. One that
   outlives the Service carries no reference to it: confirm the label, then delete it
   by hand.

### A release nothing will uninstall

Argo CD uninstalls a vcluster release only when the vcluster Application carries its
resources finalizer at the moment it is deleted. Two states leave a release running that
nothing will uninstall. The teardown then holds on its first gate forever, since the
release's syncer keeps its host objects:

- **The Application is gone.** Operators up to 0.8.1 wrote it without the finalizer,
  so deleting a vcluster-tier Platform under one of them removed the Application at once.
  A later operator readies an Application that is still there before deleting it, but it
  cannot uninstall through one that is already gone.
- **The Application is being deleted without the finalizer.** Kubernetes adds no finalizer
  to an object that is being deleted. An Application already deleting, held by some other
  finalizer, keeps what it has. When that other finalizer clears, the Application goes and
  the release stays.

The signs:
- The Platform is held in deletion.
- The release's objects are still in the namespace, under the names the pinned chart
  renders (`scripts/vcluster-render-inventory.txt`).
- Either there is no vcluster Application, or there is one with a `deletionTimestamp`
  whose finalizers do not include `resources-finalizer.argocd.argoproj.io`.

```bash
# NotFound, or a deletionTimestamp with finalizers that leave out resources-finalizer.argocd.argoproj.io
kubectl -n argocd get application <name>-vcluster \
  -o jsonpath='{.metadata.deletionTimestamp} {.metadata.finalizers}{"\n"}'
kubectl -n "$NS" get statefulset/vcluster service/vcluster service/vcluster-headless \
  role/vc-vcluster rolebinding/vc-vcluster secret/vc-config-vcluster \
  serviceaccount/vc-vcluster serviceaccount/vc-workload-vcluster
```

Delete them by hand. The vcluster's Service owns the objects its syncer created, so
the garbage collector removes those with it, and the drain gate clears on a
following pass. An Application still held by another finalizer goes once that
finalizer's owner clears it. Leave that finalizer to its owner.

```bash
kubectl -n "$NS" delete statefulset vcluster
kubectl -n "$NS" delete service vcluster vcluster-headless
kubectl -n "$NS" delete rolebinding vc-vcluster
kubectl -n "$NS" delete role vc-vcluster
kubectl -n "$NS" delete secret vc-config-vcluster
kubectl -n "$NS" delete serviceaccount vc-vcluster vc-workload-vcluster
```

Never remove the `Platform`'s own finalizer to unstick it. The host cleanup after the
gates deletes the namespace, the IAM role and the Pod Identity associations, and a
dropped finalizer leaves them behind. The operator revokes the impersonation grant, the
ClusterRole and ClusterRoleBinding `$NS-impersonate`, before the gates. While the log
shows `impersonate RBAC cleanup failed; will retry`, a dropped finalizer leaves that too.

## Postmortem

Required if any tenant's fleet was unable to serve for > 30 minutes. Capture:

- root cause (ArgoCD absent / OOM / chart failure / naming mismatch / other),
- whether the host containment held (no synced pod escaped quota/PSS/netpol — it should have; if not, that's a separate, higher-severity finding),
- for a naming mismatch: the upstream vcluster change and whether the byte-identity test should have caught it pre-upgrade.
