# Runbook — deploy the agent platform end-to-end

How to stand up the agent platform from scratch, both locally (kx) and on real
EKS, and tear it down. Do the steps in order; each depends on the previous.

Repos involved: `landing-zone` (AWS substrate), `eks-gitops` (ArgoCD addon
catalog), `eks-agent-platform` (the operator + agent-plane mirror), `kx` (local
kind mirror), `portal` (tenant ops UI).

---

## A. Local (kx) — control plane only, no AWS

```bash
cd kx
task up                          # kind + core stack (cilium, cert-manager, argocd, …)
task stack:ai-platform:enable    # Envoy AI Gateway + the operator
```

`ai-platform:enable` installs the operator too (built from the sibling
`eks-agent-platform` checkout + kind-loaded; override the path with
`KX_EKS_AGENT_PLATFORM_DIR`). It runs `--disable-aws`, so the operator builds no AWS
clients and every AWS step is skipped (the tenant, scheduler-invoke, session and eval
IAM roles and their policies, Pod Identity, schedule groups, the artifacts bucket
policy, and the budget and SLO reconcilers' AWS calls) — the k8s tenant boundary
still reconciles fully.

```bash
kubectl apply -f ../eks-agent-platform/examples/blank-tenant/platform.yaml
kubectl get platform blank -n eks-agent-platform -o jsonpath='{.status.phase}'   # → Ready
/path/to/cloudgov platform audit --kubeconfig ~/.kube/config                     # k8s-side PASS
```

There is no AWS side under `--disable-aws`, so the tenant-role and Pod Identity
checks are skipped with a note and the k8s-side audit reports clean. The agent
plane (ModelGateway/AgentFleet) reaches Ready against the local
Envoy AI Gateway.

---

## B. Real EKS

### B0. Prereqs

- AWS creds for the target account. Confirm:
  `aws sts get-caller-identity --profile <profile>`.
- Confirm Bedrock model access in the region:
  `aws bedrock list-foundation-models --region <r> --by-provider anthropic`.
- Set the dev account ID **locally** (do NOT commit — the public repo keeps the
  `111111111111` placeholder): edit
  `landing-zone/live/aws/<account>/account.hcl` → real account ID.
- Bootstrap the Terraform state bucket once:
  `landing-zone/scripts/init-backend-aws.sh <account_id> <region>`.

Set `AWS_PROFILE=<profile>` for every `terragrunt`/`aws` command below.

### B1. Substrate (landing-zone), in dependency order

From `landing-zone/live/aws/<account>/<region>/<env>/`, `terragrunt apply` each:

1. `network` — VPC, subnets, 1 NAT, interface endpoints.
2. `cluster` — EKS + a Graviton node group. `enable_cluster_creator_admin_permissions`
   is on, so the applying principal gets cluster-admin automatically (no manual
   access entry). Then: `aws eks update-kubeconfig --name <cluster> --region <r>
--profile <profile> --alias <cluster>` → `kubectl --context <cluster> get nodes`.
3. `managed-monitoring` — the AMP + AMG workspaces. Publishes the AMP endpoints
   to Secrets Manager (External Secrets syncs them to the Grafana data source and
   grafana-agent) and the AMG workspace URL to SSM. `cluster-bootstrap` reads that
   URL (its `enable_managed_monitoring` is on by default) to annotate the cluster
   Secret, so apply this before `cluster-bootstrap`.
4. `cluster-bootstrap` — installs cilium (ENI mode, replaces VPC-CNI) + ArgoCD +
   an app-of-apps pointing at `eks-gitops/applicationsets`. It also registers the
   cluster as an ArgoCD cluster Secret carrying the `eks-agent-platform/enabled=true`
   label, the operator-role-arn annotation the operator ApplicationSet reads, and
   the `monitoring/grafana-url` annotation the dashboards ApplicationSet injects
   into the Grafana CR. ArgoCD then syncs the addon catalog onto every labeled
   cluster: `addons-ai-platform` (Envoy AI Gateway), `addons-argo-platform`
   (argo-workflows/rollouts/events), and `addons-agent-operator` (the operator
   itself).
5. `bedrock-guardrail`, then `agent-iam`. `bedrock-guardrail` is the
   environment's Bedrock guardrail, which `agent-iam` reads at apply.
   `agent-iam` is the operator IRSA role (path-scoped, boundary-gated), the
   tenant permissions boundary + baseline policies, and the SSM params the
   operator reads (`/eks-agent-platform/<cluster>/agent-iam/*`), among them the
   guardrail's id and numbered version.
6. `tenant-substrate` — the datastores every tenant declared in its Platform's
   `spec.datastores`, provisioned from that declaration by one generic
   component. There is no per-app component to add for a new tenant.

Confirm addons converge: `kubectl --context <cluster> get applications -n argocd`
(cert-manager, external-secrets, cilium, envoy-ai-gateway, argo-workflows,
gpu-operator, nvidia-dra-driver, neuron-device-plugin, the operator + its
eval-runtime, … Synced/Healthy).

Confirm Envoy AI Gateway's `AIGatewayRoute` has the backend reference's
`bodyMutation` field, which carries a Converse chat route's guardrail:
`kubectl --context <cluster> explain aigatewayroute.spec.rules.backendRefs.bodyMutation`
prints the field's description. `error: field "bodyMutation" does not exist`
means this AI Gateway has no such field. The operator writes with strict field
validation, so the API server then refuses the `AIGatewayRoute` of every
ModelGateway with a guarded route, and each goes `Failed` with `RoutesReconciled`
naming the field. A route stored while the CRD had the field stays in place and
is served without it, so a Converse chat route there reaches Bedrock without its
guardrail. Move the AI Gateway to v1.3.0, the version the operator is built
against, before a tenant's ModelGateway serves a Converse chat route.

### B1b. Agent-platform AWS substrate (`eks-agent-platform/terraform`)

Apply once `agent-iam` (B1 step 5) and the cluster exist. This tree is the
operator's own AWS substrate — `agent-egress`, `eval-runtime`,
`cost-access`, `kill-switch` — and writes the
SSM parameters the operator loads at startup
(`/eks-agent-platform/<cluster>/{kill-switch,cost-pipeline,eval-runtime}/*`). `agent-iam` is **not** here — landing-zone owns it (B1 step
5), and it is also the sole owner of the model-artifacts + eval-reports buckets
and their `/eks-agent-platform/<cluster>/model-artifacts/*` SSM keys; this tree reads
the operator role, tenant baseline, and the eval-reports/model-artifacts buckets
from that landing-zone SSM contract.

From `eks-agent-platform/`, export `AWS_ACCOUNT_ID` (it names the state bucket)
and the `TF_VAR_*` infrastructure identifiers the orchestrator supplies —
`TF_VAR_logs_kms_key_arn` (lz-secrets); the
agent-egress VPC / subnet / route-table / security-group IDs (lz-network /
lz-cluster); `TF_VAR_node_role_name` (lz-cluster, changes on cluster recreate) —
then apply in dependency order:

```bash
task tofu:apply CLUSTER=<cluster> COMPONENT=all   # terragrunt run --all resolves the graph
```

Verify the eval runtime keys:
`aws ssm get-parameters-by-path --path /eks-agent-platform/<cluster>/eval-runtime/ --query 'Parameters[].Name'`
lists `runner_namespace` and `eval_reports_bucket`. This tree creates no Pod
Identity association. The operator mints each Platform's eval identity from
those two values when the Platform reconciles, and B3 verifies it. The operator
reads the keys it takes from this tree once, in the SSM sweep that registers its
reconcilers, and that sweep succeeds as soon as the keys `agent-iam` publishes
(B1 step 5) are in SSM. An operator that registered its reconcilers before this
apply holds none of them, and mints no eval identity, until it restarts:
`kubectl --context <cluster> rollout restart deployment -n eks-agent-platform -l app.kubernetes.io/name=operator`.

### B2. Operator on EKS

The operator syncs itself. The `addons-agent-operator` ApplicationSet in
eks-gitops git-sources `charts/operator` and targets every cluster carrying
`eks-agent-platform/enabled=true`. It injects the per-cluster bits the chart
can't hardcode — the operator IAM role ARN and the eval-reports bucket — from
the annotations `cluster-bootstrap` publishes on the ArgoCD cluster Secret. Eval
runs take no role ARN from the chart: the operator mints each Platform's eval
role and binds it by Pod Identity. The cluster name comes from
SSM
(`/eks-agent-platform/<cluster>/cluster/name`), read by the operator's config
loader. So once B1 step 4
landed, the operator (with the AWS reconcile ON and its eval-runtime bundle
enabled by the chart defaults) is already on its way. Get the image
published so the ApplicationSet has something to pull:

- **Published (preferred):** push a release tag in `eks-agent-platform` →
  `release.yaml` builds a multi-arch image to
  `ghcr.io/nanohype/eks-agent-platform/operator:<version>`.
- **Dev/in-account ECR:** build for the node arch and push to ECR — see the
  arch gotcha below.

The operator loads the rest of its config (tenant IAM path, baseline +
boundary ARNs) from SSM via its IRSA role. Verify:
`kubectl --context <cluster> logs -n eks-agent-platform -l app.kubernetes.io/name=operator`
→ "reconcilers registered against the operator substrate".

**First-boot fallback.** If you need the operator up before the ApplicationSet
reconciles (or you're debugging outside ArgoCD), install the chart by hand with
the same per-cluster values:

```bash
helm upgrade --install eks-agent-platform eks-agent-platform/charts/operator \
  --kube-context <cluster> -n eks-agent-platform --create-namespace \
  --set image.repository=<registry>/eks-agent-platform/operator \
  --set image.tag=<version> \
  --set serviceAccount.annotations."eks\.amazonaws\.com/role-arn"=<agent-iam operator role ARN> \
  --set config.environment=<env> --set config.region=<r> \
  --set config.clusterName=<cluster> \
  --set evalRuntime.evalReportsBucket=<eval-reports bucket> \
  --set networkPolicy.engine=cilium --wait
```

### B2b. Argo CD sync impersonation, after the operator that renders it

From the operator release that carries it, every Platform's AppProject names an Argo
CD sync ServiceAccount for each destination it allows (`destinationServiceAccounts`),
and the operator writes and binds it ("Tenant sync identity" in
`charts/operator/README.md`). Argo CD ignores them until its sync impersonation is on,
and turning it on is what holds a tenant's Applications to what they may write.

The switch covers every Application in the cluster, not only the tenants'. Once it is
on, with enforcement at its default, Argo CD fails a sync whose project names no
ServiceAccount for the Application's destination. So every project an Application
syncs through needs entries first, the platform's own included: landing-zone's
`platform` project, and the `default` project its app-of-apps syncs through, name
none of their own.

A tenant whose Applications sync through a shared project, as the default
ApplicationSet path does through `platform`, syncs as whatever that project names for
its namespace. An entry for `tenants-*` naming `argocd-sync`, listed before any
catch-all, makes that the Platform's own identity: Argo CD takes a ServiceAccount named
without a namespace from the Application's destination namespace, and the first entry
that matches wins.

The order:

1. Upgrade the operator chart to a release that renders the sync identity. The chart
   carries the tenant-sync ClusterRoles and the operator's right to bind them. Let the
   operator reconcile every Platform.
2. Give every other project an Application syncs through its `destinationServiceAccounts`.
3. Check that every project an Application syncs through names at least one. This
   prints each project that does not, so it prints nothing when the cluster is ready:

   ```bash
   kubectl --context <cluster> get applications.argoproj.io,appprojects.argoproj.io -A -o json \
     | jq -r '[.items[] | select(.kind == "AppProject" and ((.spec.destinationServiceAccounts // []) | length > 0)) | .metadata.name] as $named
       | [.items[] | select(.kind == "Application") | .spec.project] | unique - $named | .[]'
   ```

   It checks projects, not destinations. Each Platform's project names one for every
   destination it allows, which the operator's tests hold. Give any other project an
   entry for each destination its Applications use, or a catch-all as its last entry.
4. In landing-zone's `cluster-bootstrap`, set Argo CD's
   `configs.cm."application.sync.impersonation.enabled"` to `"true"` and apply it. The
   switch narrows what a sync may write, so it waits on nothing past step 3. For
   every tenant Application it closes:
   - binding itself `edit` or `admin`, or any role whose grants it does not hold, since
     Kubernetes' escalation check holds every Role and RoleBinding a sync writes within
     the tenant-sync grants;
   - writing an External Secrets kind through a project that admits one, such as a
     shared `platform`, since those grants hold none. A Platform's own AppProject
     denies them with the switch on or off.

   On the vcluster tier it also opens one thing. At its next pass over each Platform,
   about a minute later, the operator has the Platform's project admit every
   cluster-scoped kind, which then lands in the tenant's own vcluster alone
   ([threat model](../adr/0003-threat-model.md#tenant-attacks-operator)). Where the
   switch is already on, the first pass after step 1's upgrade does it. Each
   vcluster-tier Platform says whether its project does, as of its last pass, and if
   not, why:

   ```bash
   kubectl --context <cluster> get platforms.platform.nanohype.dev -A -o json \
     | jq -r '.items[] | .metadata.name as $platform | .status.conditions[]?
       | select(.type == "ClusterScopedKindsAdmitted") | "\($platform): \(.status), \(.message)"'
   ```
5. Sync a tenant's Application and a platform add-on's, and confirm both succeed. A
   tenant Application that writes a kind outside the tenant-sync ClusterRole now
   fails with a forbidden error naming the kind. Widen the role with a ClusterRole
   carrying its aggregation label, as the chart's README describes, though never with
   an External Secrets kind: the External Secrets controller reads with its own role,
   so a tenant's ExternalSecret reaches secrets that are not the tenant's. A tenant
   chart that ships an ExternalSecret through its Platform's own project fails to sync
   whatever the role holds, since that project denies it; through a shared project, the
   role refuses it. Its pods read those secrets through the Platform's
   `spec.identity.directSecretReads` instead: by the AWS SDK, through the tenant role,
   from the tenant's own prefix. On cilium the same field opens Secrets Manager's
   regional hostname in the tenant's egress policy.
6. Confirm eks-gitops' admission policy enforces every rule ADR 0003's Planned
   hardening lists for a tenant namespace, and that its `aws-secrets-manager` store's
   `conditions` leave the tenant namespaces out. RBAC grants a kind and a verb, not
   what an object says, so these stay open with the switch on or off until the policy
   is enforcing. It closes a tenant's:
   - pod run under any ServiceAccount but the namespace's tenant runtime account,
     `argocd-sync` and the gateway's `<platform>-gateway` among them, and a
     `kubernetes.io/service-account-token` Secret minted for one;
   - binding of its grants to a subject outside the namespace, such as
     `system:authenticated`;
   - `NetworkPolicy` that declares egress, and update or delete of one the operator
     wrote;
   - pod wearing Envoy Gateway's proxy labels outside Envoy Gateway's own chain;
   - Cilium or External Secrets kind written directly through the API, which the
     Platform's AppProject already refuses its Applications.

To back out the switch:

1. Change no Application's destination or project from here until step 5 prints
   nothing. With the switch off Argo CD syncs with its controller's rights again, so
   while a tenant's project still admits cluster-scoped kinds, an Application in it that
   names the host can write any of them there.
2. Wait until this prints nothing. It lists each Application that names another cluster
   from a project still admitting those kinds. The operator empties such a project's
   list at its next pass:

   ```bash
   kubectl --context <cluster> -n argocd get applications.argoproj.io,appprojects.argoproj.io -o json \
     | jq -r '([.items[] | select(.kind == "AppProject" and ((.spec.clusterResourceWhitelist // []) | length > 0)
           and any(.spec.destinationServiceAccounts[]?; .defaultServiceAccount | endswith(":argocd-no-access")))
         | {key: .metadata.name, value: .spec.destinations[0].server}] | from_entries) as $open
       | .items[] | select(.kind == "Application") | $open[.spec.project // ""] as $own | .spec.destination as $to
       | select($own and (if ($to.server // "") == "" then $to.name != ($own | split(".")[1])
           else ($to.server | sub("/+$"; "")) != $own end)) | .metadata.name'
   ```
3. Restart Argo CD's application controller. Each attempt of a sync goes by the project
   as it was when the attempt began, and looks at the switch only once it has rendered.
   So an attempt on the host that began before the operator emptied the list would write
   there if the switch went off while it rendered. This prints each pod it deletes and
   returns once they are gone, and their attempts with them. The new pods go by the
   projects as they are. If it prints no pod, Argo CD's controller has another label
   here and is still running, so find its pods and delete those:

   ```bash
   kubectl --context <cluster> -n argocd delete pods \
     -l app.kubernetes.io/name=argocd-application-controller
   ```
4. Set the switch to `"false"` and apply it.
5. Wait until this prints nothing. It lists each Platform's project still admitting
   cluster-scoped kinds. It reads the projects themselves, since a Platform's condition
   is as old as its last pass, and knows one by the account that only the operator
   names, since a label can be changed by hand. If another operator pod has taken over
   since step 4, run it once more a few minutes later: the pod before it may still have
   opened a list, which the next pass empties:

   ```bash
   kubectl --context <cluster> -n argocd get appprojects.argoproj.io -o json \
     | jq -r '.items[] | select(((.spec.clusterResourceWhitelist // []) | length > 0)
         and any(.spec.destinationServiceAccounts[]?; .defaultServiceAccount | endswith(":argocd-no-access")))
       | .metadata.name'
   ```

The operator passes over a Platform about a minute after its last pass, up to about 17
minutes after one that failed, and empties the list before any step whose failure ends
the pass. An operator run with `--disable-aws` makes no pass of its own after the
switch. A restarted operator passes over every Platform straight away.

A project still listed after that has no pass coming. Its
`agents.nanohype.dev/platform` label no longer names its Platform, which the operator's
log and an `AppProjectNotOwned` event say, or its Platform is gone. Empty its list by
hand, then delete the project or put its label back:

```bash
kubectl --context <cluster> -n argocd patch appprojects.argoproj.io <project> \
  --type merge -p '{"spec":{"clusterResourceWhitelist":[]}}'
```

While a project's list is empty, a tenant Application that ships a cluster-scoped kind
fails every sync, its other objects included. Deleting the Application removes its
namespaced objects and leaves the cluster-scoped ones in the vcluster.

### B3. Deploy tenants through the portal

**Prereq:** the `eks-pod-identity-agent` EKS addon must be installed. The
operator binds every tenant role and every Platform's eval role by EKS Pod
Identity, which is inert without it. Check: `aws eks describe-addon
--cluster-name <cluster> --addon-name eks-pod-identity-agent`.

```bash
cd portal && docker compose up -d && task dev
```

Config the worker (env): `GITOPS_TENANTS_REPO_URL` (the tenants gitops repo),
`GITOPS_TENANTS_REPO_REF`, `GITOPS_SSH_KEY_PATH`, `GITOPS_AUTHOR_NAME/EMAIL`,
`EKS_AGENT_PLATFORM_CHARTS_REPO_URL` (the operator repo, for the `charts/tenant`
boundary chart). **`GITOPS_TENANTS_REPO_URL` must equal the `repoURL` in the
eks-gitops `portal-tenants` ApplicationSet** — that's what applies the commits.
Register the EKS cluster (SlimConfig: API endpoint + CA + a `view`-bound SA
token; add the AWS provider so the connection-test assume-role runs). Then drive
create-tenant in the UI → it renders `charts/tenant` (Tenant + Platform +
BudgetPolicy + agent-plane CRs) → commits to `tenants/<cluster>/<tenant>.yaml` →
the `portal-tenants` ApplicationSet applies it → the operator provisions the
namespace + real per-Platform IAM + Pod Identity + the `tenant-key-access`
policy naming the tenant's own key → the watcher lists the Tenant back into the
portal inventory. The app workloads land separately via the `apps-tenants`
ApplicationSet, with per-env values from `tofu output`.

> The write→read loop (render → commit → apply → reconcile → watcher observes) was
> validated on kx on 2026-05-31: the rendered Tenant + Platform reconcile to Ready
> and the Tenant appears under the watcher's `tenants.platform.nanohype.dev` query,
> cloudgov-clean. NOT yet exercised on real EKS: the full portal stack
> (server/worker/DB) + the `portal-tenants` ApplicationSet's ArgoCD apply — verify
> those on first EKS use. (On kx, ArgoCD is idle by design, so the rehearsal applied
> the rendered manifest directly.)

Verify each Platform's eval identity bound. Its `EvalIdentityReady` condition is
`True` with reason `Bound`, and the message names the ServiceAccount and the role:
`kubectl --context <cluster> get platform <name> -n <namespace> -o jsonpath='{.status.conditions[?(@.type=="EvalIdentityReady")].message}'`
→ `ServiceAccount <eval-namespace>/<eval-serviceaccount> is bound by EKS Pod Identity to role <arn>`.
`aws eks list-pod-identity-associations --cluster-name <cluster> --namespace
<eval-namespace> --service-account <eval-serviceaccount>` returns the
association id, and `aws eks describe-pod-identity-association --cluster-name
<cluster> --association-id <id>` shows a `roleArn` equal to the Platform's
`status.evalRoleArn`, the `<cluster>-<platform>-eval` role under the tenant IAM
path. The namespace is `runner_namespace` (B1b), and the ServiceAccount is
`eval-<platform>`, hash-truncated to 63 characters for a long Platform name. A
`False` condition says why in its reason and message, and no eval run is
submitted for the Platform until it is `True`. Each pass that fails, rather than
defers, counts on `agents_eval_identity_unbound_total`. A Platform that reaches
Ready with no `EvalIdentityReady` condition is reconciled by an operator that
mints no eval identity: it holds no eval-reports bucket (see the restart in
B1b), or it lacks its IAM or EKS client. An eval run's pods carry
`AWS_CONTAINER_CREDENTIALS_FULL_URI` (Pod Identity), not
`AWS_ROLE_ARN`/`AWS_WEB_IDENTITY_TOKEN_FILE` (IRSA). The chart's
`evalRuntime.namespace` must equal `runner_namespace`: the operator creates each
eval ServiceAccount and submits every run in `runner_namespace`, the chart
installs the `eval-runner` WorkflowTemplate in `evalRuntime.namespace`, and a run
resolves its template only in its own namespace.

Verify the schedule group of each Platform that declares the
`eventBridgeScheduler` capability carries its tags. Its `ScheduleGroupTagged`
condition is `True` with reason `Converged`:
`kubectl --context <cluster> get platform <name> -n <namespace> -o jsonpath='{.status.conditions[?(@.type=="ScheduleGroupTagged")].reason}'`
→ `Converged`. `NotConverged`, with `False`, names the refused call in the
condition's message, and `agents_schedule_group_tags_unconverged_total` counts
each pass that leaves the tags unset. An `AccessDeniedException` there means the
operator's role lacks the `TenantScheduleGroup` grant of landing-zone's
`agent-iam`, as an operator rolled out before that apply does: apply
`agent-iam`, and the next reconcile sets the tags. Until then the Platform is
still Ready and its schedules still run, but their invocations bill under
whatever `PlatformId` the group carries. A Platform with no `ScheduleGroupTagged`
condition declares no `eventBridgeScheduler`, or is reconciled by an operator
without its IAM or Scheduler client.

### B4. Validate

```bash
<cloudgov> platform audit --kubeconfig ~/.kube/config   # 0 findings (k8s + AWS identity)
```

Spot-check: tenant IAM role exists at `…:role/eks-agent-platform/tenants/<cluster>-<platform>-tenant`
with the permissions boundary attached and a trust policy admitting only
`pods.eks.amazonaws.com`. The `(namespace, service-account)` binding lives in the
Pod Identity association, not the trust policy: `Platform.status.podIdentity`
names it, and `aws eks list-pod-identity-associations --cluster-name <cluster>
--namespace <status.podIdentity.namespace> --service-account
<status.podIdentity.serviceAccount>` returns its association id;
`aws eks describe-pod-identity-association --cluster-name <cluster>
--association-id <id>` shows a `roleArn` equal to `status.podIdentity.roleArn`.
The ServiceAccount is `tenant-runtime` under namespace isolation and the
vcluster-translated host name under `spec.isolation: vcluster`.
`Platform.status.gatewayPodIdentity` names the second association, binding the
ModelGateway's Envoy ServiceAccount `<platform>-gateway` to the same role, and
checks out the same way. A ModelGateway reports `Ready` only once Envoy Gateway
reports its Gateway `Programmed` and every Ready, non-terminating Envoy pod of
that Gateway carries a ready `ai-gateway-extproc` container; one held at
`Provisioning` says which on its `DataPlaneProgrammed` condition —
`GatewayNotProgrammed` carries Envoy Gateway's reason, `NoReadyEnvoyPod` means
no Ready, non-terminating Envoy pod of the Gateway was found, and
`ExtProcNotInjected` or `ExtProcNotReady` name the pods that cannot sign a
request yet. `Unknown`/`EnvoyPodsUnreadable` means the operator could not read
those pods at all — check its pods `get`/`list` grant and its log — and holds
`Provisioning`, with nothing published, until a read succeeds. A ModelGateway at
`Failed` had a resource refused by the API server, and `RoutesReconciled` names
it with the field or value refused. A field the CRD does not define means the
Envoy Gateway, Envoy AI Gateway or Gateway API installed is not the release the
operator renders for. A value it does not admit is the ModelGateway asking for
more than that release holds, such as more than 15 routes on one gateway, the
most an `AIGatewayRoute` takes in Envoy AI Gateway v1.3.0. Tenant `/readyz`
green.

`ExtProcNotInjected` for a minute or so on a new gateway is usually expected,
not a fault. Envoy AI Gateway injects the extproc only when a pod is created, and
admits the pod without it when the Gateway's filter-config Secret does not exist
yet — which it cannot for the first pod, because its controller writes that
Secret only once the Envoy Deployment exists. Envoy Gateway still reports the
Gateway `Programmed` on that pod, which answers every model request with HTTP
500, and Envoy AI Gateway then rolls the Deployment to a second ReplicaSet that
carries the extproc. The ModelGateway holds `Provisioning`, publishing no
endpoint or routes, until that rollout has replaced the pod. If it persists,
the cause is not that window: Envoy AI Gateway's pod webhook may not be
installed, or its namespace or object selector may not match the tenant
namespace, so the pod was never sent to it and was admitted unmutated; or its
controller may not be rolling the Deployment.
`kubectl get pods -n tenants-<platform> -l
gateway.envoyproxy.io/owning-gateway-name=<platform>-gateway` shows which pods
lack the container, and Envoy AI Gateway's controller log says why it has not
rolled them.

The hold covers what reads `status.routes`. A tenant app configured with the
gateway Service URL directly (`http://<platform>-gateway.tenants-<platform>.svc.cluster.local:8080`)
does not wait for it, and still reaches the sidecar-less first pod for that
window on every new gateway. Closing that needs Envoy AI Gateway's webhook to
deny, rather than admit unmutated, an Envoy pod created while AIGatewayRoutes
exist for its Gateway and the filter-config Secret is missing, so the
ReplicaSet retries the create once the Secret is there — an upstream change
worth proposing, not something the operator can do from here.

On a cluster upgraded from an operator that ran the gateway under
`tenant-runtime`, also check that `tenant-runtime` is no longer Envoy Gateway's:
`kubectl get sa tenant-runtime -n tenants-<platform> -o yaml` shows no
`app.kubernetes.io/managed-by: envoy-gateway` or `gateway.envoyproxy.io/*` label,
no owner reference to a Gateway, and no `automountServiceAccountToken: false`.
Envoy Gateway 1.8 left all three on it, and either of the first two lets the
account be deleted with the Gateway or by Envoy Gateway's sweep of proxy
ServiceAccounts once the gateway moves to `<platform>-gateway`. The operator
strips them before it renders that move, holding the ModelGateway in `Pending`
for one requeue with a message naming the release; one stuck there means Envoy
Gateway keeps re-adopting the account, which only Envoy Gateway older than 1.10
does — upgrade it.

### B5. Teardown (reverse order — stops spend)

1. **Delete the Platform CRs first** so the operator finalizer reaps the
   operator-created tenant IAM roles (they're outside Terraform state — if you
   skip this they orphan). Confirm `aws iam get-role` → NoSuchEntity.
2. From `eks-agent-platform/`, with the B1b exports set,
   `task tofu:destroy CLUSTER=<cluster> COMPONENT=all` (the B1b tree). Then from
   `landing-zone/live/aws/<account>/<region>/<env>/`,
   `terragrunt destroy` `tenant-substrate`, then `agent-iam`, then
   `bedrock-guardrail`, then
   `cluster-bootstrap` (uninstalls cilium/argocd — do it while the cluster's up),
   then `managed-monitoring`, then `cluster`, then `network`.
3. Confirm zero billable resources: `aws eks list-clusters`,
   `aws ec2 describe-nat-gateways --filter Name=state,Values=available`,
   `aws ec2 describe-vpcs --filters Name=tag:Project,Values=landing-zone`.
4. Revert the local `account.hcl` back to the placeholder.

---

## Gotchas (fixed-forward, or watch for)

- **A per-cluster `<cluster>-bedrock-baseline` guardrail:** this tree no longer
  creates one; the operator's baseline guardrail is the environment's, which
  landing-zone's `agent-iam` publishes. A cluster that still holds that
  guardrail, or `/eks-agent-platform/<cluster>/bedrock/baseline_guardrail_id`
  and `baseline_guardrail_version`, has them from the `bedrock` unit this tree
  carried through cb87d5e, which `COMPONENT=all` no longer reaches. The operator
  reads the `agent-iam` keys at startup and again at most every five minutes,
  and an operator that finds no baseline serves those routes without one, so
  retire the unit in this order:
  1. Apply landing-zone's `bedrock-guardrail`, then `agent-iam` (B1 step 5).
  2. Roll out an operator release that reads the `agent-iam` keys.
  3. Check that no ModelGateway names a route as unguarded for want of a
     baseline: `kubectl get modelgateways -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}: {.status.conditions[?(@.type=="GuardrailUnenforced")].message}{"\n"}{end}'`
     prints no `no guardrail resolved`.
  4. Destroy the unit from that commit:
     `git worktree add ../eap-bedrock cb87d5e && (cd ../eap-bedrock && task tofu:destroy CLUSTER=<cluster> COMPONENT=bedrock)`.

  An operator release older than this change, run after step 4, finds no
  baseline either.
- **cilium + NetworkPolicy:** the operator (and any apiserver-egress workload)
  needs `networkPolicy.engine=cilium`; a vanilla NetworkPolicy can't allow
  kube-apiserver egress under cilium. (Fixed in the chart.)
- **EKS image arch:** Graviton nodes need an arm64 image. The Docker _default_
  driver silently ignores buildx `TARGETARCH`, so a local
  `docker buildx build --platform linux/arm64` can still produce amd64 — pass
  `--build-arg TARGETARCH=arm64 --no-cache --provenance=false` (the provenance
  attestation manifest also confuses kubelet platform selection). The
  `release.yaml` CI build is already multi-arch, so a published tag avoids this.
- **imagePullPolicy:** `IfNotPresent` + an unchanged tag caches the old image on
  the node — bump the tag or force a re-pull when iterating.
- **EKS kube-version:** the operator chart's `kubeVersion` allows the EKS
  pre-release suffix (`v1.35.x-eks-…`). (Fixed.)
- **Upstream chart value schemas:** don't inject `clusterName`/`vpcId` (or other
  unknown `--set` values) into upstream charts with strict schemas (cert-manager,
  envoy-ai-gateway) — they fail to render. (Fixed in the ApplicationSets.)
- **Operator IAM idempotency GetRole:** IAM authorizes a call naming a role
  that does not exist against the bare-name (root) ARN, not the tenant path the
  operator's grants are scoped to. The tenant role's pre-create `GetRole`
  therefore needs the `<cluster>-*-tenant` name pattern beside the scoped path
  (`agent-iam`'s `TenantRoleRead` statement). The eval role needs no such
  grant: the operator reads AccessDenied on its existence check as "no role
  under the tenant path holds this name" and lets `CreateRole`, which names the
  path, settle it. A Platform whose eval identity cannot be minted still
  reaches Ready and reports why on its `EvalIdentityReady` condition.
- **Platform held terminating on its eval role:** on delete, the operator reads
  AccessDenied on the eval role as an absent role only when the Platform's
  `status.evalRoleArn` is empty. With a role recorded, the finalizer logs
  `iam GetRole <cluster>-<platform>-eval: ... AccessDenied ...; status.evalRoleArn
  records <arn>` and retries rather than leave the role and its eval-reports
  grant behind. If the role still exists, restore the operator's read of the
  tenant path and the finalizer deletes it. If it was deleted out of band, clear
  the record and the finalizer releases:
  `kubectl patch platform <name> -n <namespace> --subresource=status --type=merge -p '{"status":{"evalRoleArn":null,"evalNamespace":null}}'`.
- **Platform held terminating under `--disable-aws`:** an operator without its
  IAM and EKS clients cannot remove an eval identity a Platform records, so
  its finalizer logs `status.evalRoleArn records eval role <arn>, and this
  reconciler has no IAM and EKS clients to remove it ...` and retries. Run the
  operator with its AWS clients and the finalizer removes the identity and
  releases. An eval runtime that is no longer configured does not hold it: the
  finalizer removes whatever `status.evalRoleArn` and `status.evalNamespace`
  record.
