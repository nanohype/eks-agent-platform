# charts/operator

Helm chart for the eks-agent-platform operator: CRDs + Deployment + RBAC + Service + ServiceMonitor + NetworkPolicy + PDB, plus the eval-runtime (Argo WorkflowTemplate/AnalysisTemplate) behind `evalRuntime.*`.

## Install

```bash
# OCI (once published)
helm install operator oci://ghcr.io/nanohype/eks-agent-platform/charts/operator \
  --version 0.6.8 \
  --namespace eks-agent-platform --create-namespace \
  --set serviceAccount.annotations."eks\.amazonaws\.com/role-arn"="arn:aws:iam::<acct>:role/<env>-<cluster>-eks-agent-platform-operator" \
  --set config.environment=dev \
  --set config.region=us-west-2

# Local
helm install operator ./charts/operator -n eks-agent-platform --create-namespace
```

## CRDs

CRDs are bundled in `crds/` and populated by `make manifests` in `operators/`. Helm install/upgrade does **not** modify existing CRDs (this is Helm's default; safe for re-installs). To roll a CRD change, apply `crds/` directly: `kubectl apply -f charts/operator/crds/`.

## Values

See [`values.yaml`](./values.yaml). Highlights:

- `serviceAccount.annotations."eks.amazonaws.com/role-arn"` — required; the operator IRSA role from `landing-zone/components/aws/agent-iam`
- `reconcilers.budget.requeueInterval` — production: 1h, dev: 5m
- `metrics.secure` — **default true**: serve metrics over HTTPS and require each scrape to authenticate + authorize (controller-runtime's authn/authz filter — TokenReview + a SubjectAccessReview on `/metrics`), so the endpoint rejects unauthenticated scrapes at the HTTP layer, not just via NetworkPolicy. The chart wires the operator SA for token review and a metrics-reader SA + token the ServiceMonitor presents. A plaintext annotation-based scraper cannot read the endpoint while secure, so the `prometheus.io/scrape` pod annotations are suppressed; scrape via the authenticated ServiceMonitor or an agent that presents the metrics-reader token over https. Set false only where no kube-apiserver is reachable to review tokens.
- `metrics.serviceMonitor.enabled` — requires Prometheus operator CRDs (from `eks-gitops`)
- `networkPolicy.metricsScrapers` — the pods the NetworkPolicy admits to the metrics port: each entry names a `namespace` and, optionally, `podLabels` the pods must carry. The default admits every pod in `monitoring`, and an empty list is refused, since the rule would then admit every source. A scraper on the host network reaches the port as its node: no entry admits it from another node, and neither engine lets a pod refuse its own node.
- `networkPolicy.tenantMetricsScrapers` — the pods every Platform namespace's `tenant-ingress` policy admits metrics scrapes from: entries shaped as `metricsScrapers`' are, each with an optional `ports` list as well. The operator writes that policy, so the chart passes the list as `--tenant-metrics-scrapers`, and it applies whatever `networkPolicy.enabled` says. An entry admits its pods to every pod in the namespace, AgentSandbox and SandboxPool pods included: on the TCP ports its `ports` lists, by number or name, at most 16, or on every port without it. So list the ports a scraper reads, and name only the namespaces scrapers run in. An entry without `ports` for the same namespace and labels as one with them admits those pods on every port all the same, so do not mix the two. The default admits every pod in `monitoring`, on every port. An empty list is refused by the schema, the template and the operator, since every tenant's series would stop arriving.

### eval-runtime (`evalRuntime.*`)

The Argo Workflows runtime the operator submits EvalSuite runs to (WorkflowTemplate `eval-runner` + the gating AnalysisTemplate + the RBAC its runs hold). Enabled by default; needs the Argo Workflows CRD.

Runs hold no shared AWS identity. The operator creates one ServiceAccount per Platform in the eval runtime namespace (`eval-<platform>`), binds it by EKS Pod Identity to a `<cluster>-<platform>-eval` role scoped to that Platform's prefixes in the eval-reports bucket, and submits each run under it once the Platform reports `EvalIdentityReady=True`. The chart creates no ServiceAccount and takes no role ARN for them.

The chart's run RBAC is the Kubernetes half, and it is shared by every Platform's runs. A ClusterRoleBinding gives the eval runtime namespace's ServiceAccount group `get` on `evalsuites` and `get`/`patch` on `evalsuites/status` in every namespace, which is what writeback and the exit handler call; a RoleBinding gives the same group `create`/`patch` on `workflowtaskresults` in the eval runtime namespace for Argo's executor. So any run can read any EvalSuite and patch any suite's status, and nothing on the Kubernetes side keeps one Platform's run off another Platform's score. A grant narrowed to one suite's status would not change that: a step's outputs, the score among them, travel to the next step through `workflowtaskresults`, which Argo's executor writes namespace-wide. What separates Platforms is the IAM role, inside the bucket they share. A run cannot create a Workflow, so it cannot start one under another Platform's account.

- `evalRuntime.namespace` — must equal the `runner_namespace` that `terraform/components/eval-runtime` publishes to SSM: the operator submits runs and creates each Platform's eval ServiceAccount in the namespace it reads there, and this chart installs the WorkflowTemplate and the run RBAC in this one
- `evalRuntime.evalReportsBucket` — S3 bucket for eval reports (terraform output, injected per-cluster)
- `evalRuntime.podSecurity.version` — the Pod Security admission version, such as `v1.36`, that the namespace's enforce, audit and warn labels name. Empty leaves them unversioned, which admission reads as `latest`. Read only when the chart creates the namespace
- `evalRuntime.rollouts.enabled` — the AnalysisTemplate; **off by default** (needs the Argo Rollouts CRD)

### operator SLO — not in this chart

There are no `slo.*` values. The PrometheusRule, the AlertmanagerConfig and the
namespace that held them were removed at chart 0.6.0, and `values.schema.json`
now closes the top level, so setting one is not merely ignored — `helm template
--set slo.enabled=true` fails with `additional properties 'slo' not allowed`.

The operator's alert rules live in eks-gitops as Grafana-managed rules
(`dashboards/base/alerting/agent-operator.yaml`), evaluated against AMP rather
than by a prometheus-operator in-cluster. The `slo:` key that does exist here is
`reconcilers.slo`, which toggles the SLOPolicy reconciler in the binary and is
unrelated.

## Tenant sync identity

`templates/tenant-sync-rbac.yaml` ships the grants Argo CD's syncs hold in each Platform's tenant namespace, once Argo CD's sync impersonation is on (`application.sync.impersonation.enabled`, set where Argo CD is installed: landing-zone's `cluster-bootstrap`). From operator 0.8.2, which this chart version runs, the operator writes two identities in the namespace, names each in the project its syncs go through (`destinationServiceAccounts`), and binds it by name, below. Turn the switch on only once every project an Application syncs through names its ServiceAccounts (`docs/runbooks/deploy-end-to-end.md`, B2b):

| ServiceAccount | Syncs | Through project | Bound to |
|---|---|---|---|
| `argocd-sync` | a tenant's Applications, on the namespace tier | the Platform's | `eks-agent-platform-tenant-sync`, aggregating the ClusterRoles labelled `agents.nanohype.dev/aggregate-to-tenant-sync: "true"` |
| `argocd-vcluster-sync` | the operator's vcluster Application, on the vcluster tier | its own, `tenants-<platform>-vcluster`, admitting the vcluster chart's repository alone | `eks-agent-platform-vcluster-sync` |

- `eks-agent-platform-tenant-sync-base`, labelled into the tenant role, is what a tenant chart may write.
  - It leaves out every way into another pod: exec, attach, port-forward, ephemeral containers, and updating or patching a Pod, which could replace its image. A tenant chart's pods come from its Deployments, StatefulSets and Jobs, and a bare Pod it ships is created and deleted, not changed in place.
  - It also leaves out DaemonSets, the operator's ResourceQuota and LimitRange, and the groups the AppProject denies: the gateway's, and from operator 0.8.2 Cilium's and every External Secrets kind. An External Secrets kind reaches Secrets Manager with the External Secrets controller's own role, so a tenant's ExternalSecret, a SecretStore of its own with no auth, or a generator could read another tenant's secrets.
  - `scripts/check-chart-rbac.py` holds the tenant role, as its aggregation selects it, to that list, and fails if the chart binds either sync role itself.
- `eks-agent-platform-vcluster-sync` is what the vcluster Application writes: the verbs a sync sends on the vcluster chart's objects, and its host Role's grants, exec on pods among them, which Kubernetes requires of the Role's writer. It is not aggregated, and `scripts/check-vcluster-chart.py` fails if it becomes so.
  - `scripts/check-vcluster-chart.py` holds it to exactly the pinned chart's render.
  - Its own project keeps those grants from every tenant Application.

Kubernetes' escalation check holds every Role and RoleBinding a sync writes within these grants, so the tenant role is also what a tenant's own Roles may grant. A platform whose tenants ship another kind (Argo Rollouts, cert-manager) widens it with a ClusterRole of its own carrying the label, with no operator release, though never with an External Secrets kind, for the reason above.

RBAC grants a kind and a verb, not what an object says, so some writes these grants allow are eks-gitops' admission policy's to refuse in a tenant namespace: a pod run under any ServiceAccount but the namespace's tenant runtime account, `argocd-sync` and the gateway's among them, a ServiceAccount token Secret, a RoleBinding to a subject outside the namespace, an egress `NetworkPolicy`, and an update or delete of the operator's policies (ADR 0003, Planned hardening). The template's own comment lists them. On the vcluster tier a tenant's Applications sync into the vcluster alone, as `kube-system:argocd-sync` inside it, bound to the vcluster's `cluster-admin`; from operator 0.8.2 the Platform's project there names no destination on the host. The namespace holds two accounts bound to exec on pods, the vcluster chart's `vc-vcluster`, with the StatefulSet that runs as it, and from operator 0.8.2 the vcluster Application's `argocd-vcluster-sync`, and no tenant Application writes beside them (ADR 0003).

From operator 0.8.2, the operator reads each binding past its cache, and replaces one that a sync has rebound to anything else, since a RoleBinding's roleRef cannot change. It writes the bindings on every pass, before any AWS step, and raises a `SyncBindingRewritten` Warning event on the Platform when it had to write one again, so a subject a sync adds is gone at the next pass. A pass follows about a minute after the last one completes while AWS clients are wired, which they are unless the operator runs with `--disable-aws`; one that fails is retried on the controller's backoff, which grows to about 17 minutes. It reads, replaces and deletes no RoleBinding but `argocd-sync` and `argocd-vcluster-sync`. The switch itself covers every Application in the cluster, so every project an Application syncs through needs its own `destinationServiceAccounts` before it goes on (`docs/runbooks/deploy-end-to-end.md`, B2b). The admission policy above is a step of its own: the switch opens nothing the policy guards, so it does not wait for it.

## Required cluster capabilities

- Kubernetes 1.32+ (structured authentication config)
- Prometheus operator CRDs (for ServiceMonitor)
- ArgoCD CRDs (`AppProject`) — operator reconciles these for tenant scoping

All three are provided by `eks-gitops`.
