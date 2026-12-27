#!/usr/bin/env python3
"""Assert the pinned vcluster chart ACCEPTS the values the operator emits, and
renders the object set the isolation tier depends on.

WHY THIS EXISTS

buildVClusterValues returns a map[string]interface{}. Nothing type-checks it
against the chart: not the compiler, not `go vet`, not the unit tests. Those
tests assert what the operator EMITS — that sync.toHost.serviceAccounts.enabled
is true, that the control plane is PSS-restricted, that CoreDNS keeps
NET_BIND_SERVICE. Every one of them passes against a chart version that has
renamed the path out from under it.

So a chart bump that moved or removed a values key would ship green and break
the isolation tier at sync, on every vcluster-isolated tenant. That is not
hypothetical: 0.36.0 REMOVED sync.toHost.volumeSnapshots, and the chart fails
the render outright if a values file still sets it.

RENDERING IS NOT ENOUGH, EITHER

A bump can also SILENTLY DROP an object while exiting 0. Going 0.35.2 -> 0.36.1
drops the ClusterRole and ClusterRoleBinding: ten objects become eight, helm
exits 0, and no gate that only checks the exit code notices. That particular
drop is correct — the ClusterRole existed for sync.toHost.volumeSnapshots and
persistentVolumes, neither of which this configuration enables — but "correct"
was established by running a vcluster, not by reading the render. The next drop
might not be.

So the rendered object set is compared against a committed inventory. Any
addition or removal fails, and the reviewer decides which it is. The inventory
is the record of that decision.

WHAT IT DOES
    1. reads the pinned chart repo + version from the arguments the operator
       chart's Deployment passes the operator, which names them in every
       vcluster's Application, so the gate cannot drift from what ships — and
       requires that version of an operator given none (operators/cmd/main.go);
    2. exports the operator's own values through TestExportVClusterValues, which
       calls buildVClusterValues rather than restating it;
    3. renders the chart against them, with its crds directory as Argo CD does,
       failing on a non-zero helm exit. It renders for the minor of the org's EKS
       cluster version target, which renovate.json states as the range it holds
       the eval-runner image's kubectl to. The chart's templates branch on the
       cluster's version, so its host Role's grants can differ by minor, and
       helm's own default is the Kubernetes its client was built against, which
       moves with helm;
    4. diffs the rendered (apiVersion, kind, name) set against
       scripts/vcluster-render-inventory.txt;
    5. holds the vcluster Application's Argo CD sync identity to the render.
       Once Argo CD's sync impersonation is on, the Application syncs as that
       identity, which must write every rendered object, and Kubernetes refuses
       the chart's host Role unless the identity already holds every grant in it.
       So the operator chart's eks-agent-platform-vcluster-sync must hold each
       grant of the rendered Role, and the verbs a sync sends on each rendered
       object's kind, and nothing else, so it holds no more than the chart it
       installs needs. It must not be aggregated, since the API server would
       replace its rules with those of every ClusterRole its selector matches.
       The ClusterRoles the operator binds must be the ones the chart ships;
    6. fails a render that reaches the host outside what the tenant namespace
       holds: a ClusterRoleBinding, a grant on the tenant's Namespace object,
       which carries its Pod Security level, or anything written to another
       namespace, where the chart's own platform-rbac.yaml can put a
       RoleBinding. The vcluster tier's Platform project admits every
       cluster-scoped kind, on the premise that what a tenant writes inside its
       vcluster stays there, and a vcluster granted no more than its own
       namespace is what makes that true. The inventory lists names, not what
       they grant or where, so --write refuses to record such a render.

Refresh the inventory with --write after reviewing the diff.
"""

from __future__ import annotations

import argparse
import json
import os
import pathlib
import re
import subprocess
import sys
from collections import Counter

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import require_binary
import tempfile

try:
    import yaml
except ImportError:
    sys.exit("PyYAML required: pip install pyyaml")

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent
OPERATOR_CHART = REPO_ROOT / "charts" / "operator"
DEPLOYMENT_TEMPLATE = "templates/deployment.yaml"
SYNC_TEMPLATE = "templates/tenant-sync-rbac.yaml"
INVENTORY = REPO_ROOT / "scripts" / "vcluster-render-inventory.txt"
OPERATORS = REPO_ROOT / "operators"
SYNC_IDENTITY_GO = OPERATORS / "internal" / "controller" / "platform_sync_identity.go"
MAIN_GO = OPERATORS / "cmd" / "main.go"
# The org's EKS cluster version target, as this repository states it: the range
# renovate.json holds the eval-runner image's kubectl to, naming landing-zone's
# cluster_version default as its source. The image's own pin may sit a minor
# either side, as kubectl's version skew allows, so the rule is read, not the pin.
RENOVATE = REPO_ROOT / "renovate.json"
TARGET_DEP = "kubernetes/kubernetes"
TARGET_FILE = "packages/eval-runner/Dockerfile"
# Long enough for a cold module cache and a slow chart repository; a hang ends
# the job with its cause named rather than at the runner's limit.
GO_TIMEOUT = 600
HELM_TIMEOUT = 300

# The release name and namespace the operator installs under. Both appear in
# rendered object names, so they are part of what the inventory pins.
RELEASE = "vcluster"
# TestExportVClusterValues builds its Platform from vclusterPlatform(), whose
# namespace resolves to tenants-demo. Rendering into any other namespace would
# produce names the exported values (extraSANs, exportKubeConfig.server) do not
# agree with.
NAMESPACE = "tenants-demo"


def operator_chart(template: str) -> list[dict]:
    """The objects one of the operator chart's templates renders, with the values
    the chart ships."""
    proc = subprocess.run(
        ["helm", "template", "eks-agent-platform", str(OPERATOR_CHART), "-s", template],
        capture_output=True, text=True,
    )
    if proc.returncode != 0:
        sys.exit(f"FAIL  the operator chart's {template} does not render:\n{proc.stderr}")
    return [d for d in yaml.safe_load_all(proc.stdout) if isinstance(d, dict)]


def pinned_chart() -> tuple[str, str]:
    """(repoURL, version) as the operator chart's Deployment passes them. Given an
    argument twice, the operator takes the last."""
    passed = dict(arg.partition("=")[::2] for d in operator_chart(DEPLOYMENT_TEMPLATE)
                  for container in d["spec"]["template"]["spec"]["containers"]
                  for arg in container.get("args") or [])
    repo, version = passed.get("--vcluster-chart-repo"), passed.get("--vcluster-chart-version")
    if not repo or not version:
        sys.exit(f"FAIL  the operator chart's {DEPLOYMENT_TEMPLATE} passes no "
                 "--vcluster-chart-repo and --vcluster-chart-version")
    return repo, version


def fallback_version() -> str:
    """The chart version the operator installs when --vcluster-chart-version is
    empty, which charts/operator's schema admits. The flag's own default has to be
    the environment's and the variable assigned once, or an operator given no
    version would install one this does not read."""
    source = MAIN_GO.read_text()
    default = re.findall(r'&vclusterChartVersion, "vcluster-chart-version", ([^,]+),', source)
    assigned = re.findall(r"\bvclusterChartVersion\s*:?=(?!=)\s*(.+)", source)
    m = re.fullmatch(r'"([^"]+)"', assigned[0].strip()) if len(assigned) == 1 else None
    if default != ['os.Getenv("AGENTS_VCLUSTER_CHART_VERSION")'] or not m:
        sys.exit(f"FAIL  {MAIN_GO.relative_to(REPO_ROOT)} defaults --vcluster-chart-version to "
                 f"{', '.join(default) or 'nothing'} and assigns vclusterChartVersion "
                 f"{', '.join(assigned) or 'nothing'}, so this gate cannot tell which chart an "
                 "operator given no version installs")
    return m.group(1)


def cluster_version() -> str:
    """The EKS cluster version target's minor, as vMAJOR.MINOR.0, from the
    renovate.json rule that holds the eval-runner image's kubectl to it."""
    rules = [r for r in json.loads(RENOVATE.read_text()).get("packageRules", [])
             if TARGET_DEP in r.get("matchDepNames", []) and TARGET_FILE in r.get("matchFileNames", [])]
    allowed = rules[0].get("allowedVersions", "") if len(rules) == 1 else ""
    m = re.fullmatch(r"/\^v(\d+)\\\.(\d+)\\\./", allowed)
    if not m:
        sys.exit(f"FAIL  {RENOVATE.relative_to(REPO_ROOT)} holds no single rule for {TARGET_DEP} in "
                 f"{TARGET_FILE} whose allowedVersions reads /^vMAJOR\\.MINOR\\./, so this gate "
                 "cannot tell which Kubernetes the vcluster chart renders for")
    return f"v{m.group(1)}.{m.group(2)}.0"


def export_values(dest: pathlib.Path) -> None:
    """Run the export seam. Its output IS buildVClusterValues' output."""
    try:
        proc = subprocess.run(
            ["go", "test", "./internal/controller/", "-run",
             "TestExportVClusterValues", "-count=1"],
            cwd=OPERATORS, capture_output=True, text=True, timeout=GO_TIMEOUT,
            env={**os.environ, "VCLUSTER_VALUES_OUT": str(dest)},
        )
    except subprocess.TimeoutExpired:
        sys.exit(f"FAIL  exporting the vcluster values did not finish within {GO_TIMEOUT}s")
    if proc.returncode != 0:
        print(proc.stdout)
        sys.exit(f"FAIL  could not export vcluster values:\n{proc.stderr}")
    if not dest.exists() or not dest.stat().st_size:
        sys.exit("FAIL  TestExportVClusterValues wrote nothing — the export seam "
                 "is gone or was skipped")


def render(repo: str, version: str, values: pathlib.Path,
           kube_version: str) -> tuple[list[str], list[dict]]:
    """helm template the pinned chart for kube_version, with its crds directory as
    Argo CD does; exit non-zero if it rejects the values. Returns the (apiVersion,
    kind, name) lines and the rendered objects."""
    try:
        proc = subprocess.run(
            ["helm", "template", RELEASE, "vcluster", "--repo", repo,
             "--version", version, "-n", NAMESPACE, "-f", str(values),
             "--kube-version", kube_version, "--include-crds"],
            capture_output=True, text=True, timeout=HELM_TIMEOUT,
        )
    except subprocess.TimeoutExpired:
        sys.exit(f"FAIL  helm did not render vcluster chart {version} from {repo} "
                 f"within {HELM_TIMEOUT}s")
    if proc.returncode != 0:
        print(f"FAIL  vcluster chart {version} REJECTED the values the operator "
              f"emits.")
        print("      This is the isolation tier failing to install, caught before "
              "it ships.\n")
        print(proc.stderr.strip())
        sys.exit(1)

    docs = [d for d in yaml.safe_load_all(proc.stdout)
            if isinstance(d, dict) and d.get("kind")]
    objects = [f"{d['apiVersion']} {d['kind']} {d['metadata']['name']}" for d in docs]
    return sorted(objects), docs


def go_constant(name: str) -> str:
    """The value of a string constant in platform_sync_identity.go."""
    m = re.search(rf'^\s*{name}\s*=\s*"([^"]+)"', SYNC_IDENTITY_GO.read_text(), re.M)
    if not m:
        sys.exit(f"FAIL  {SYNC_IDENTITY_GO.relative_to(REPO_ROOT)} declares no {name}; "
                 "this gate cannot tell which ClusterRole the operator binds")
    return m.group(1)


def grants(rules: list[dict]) -> set[tuple[str, str, str]]:
    """Each (apiGroup, resource, verb) a rule list grants."""
    return {(g, r, v) for rule in rules or []
            for g in rule.get("apiGroups", []) for r in rule.get("resources", [])
            for v in rule.get("verbs", [])}


# The resource each kind the vcluster chart renders is written as. A kind the
# chart starts rendering stops the gate until it is named here, rather than
# leaving the identity that installs it short of the verbs.
KIND_RESOURCES = {
    "ConfigMap": "configmaps",
    "Deployment": "deployments",
    "Role": "roles",
    "RoleBinding": "rolebindings",
    "Secret": "secrets",
    "Service": "services",
    "ServiceAccount": "serviceaccounts",
    "StatefulSet": "statefulsets",
}
# What a sync sends for each object it writes or prunes: kubectl's apply reads it
# with get and writes it with create, patch or update, and a prune deletes it.
# Argo CD diffs against its own cache, and its server-side dry run is a patch.
INSTALL_VERBS = ("get", "create", "update", "patch", "delete")


def install_grants(docs: list[dict]) -> tuple[set[tuple[str, str, str]], list[str]]:
    """The verbs a sync sends on every rendered object's kind: what writing and
    pruning the chart's objects takes. Also returns the kinds it cannot name."""
    needed: set[tuple[str, str, str]] = set()
    unknown: list[str] = []
    for d in docs:
        resource = KIND_RESOURCES.get(d["kind"])
        if resource is None:
            unknown.append(d["kind"])
            continue
        group = d["apiVersion"].rpartition("/")[0]
        needed |= {(group, resource, verb) for verb in INSTALL_VERBS}
    return needed, sorted(set(unknown))


def sync_identity_grants() -> tuple[set[tuple[str, str, str]], list[str], bool]:
    """The grants the vcluster Application's sync identity holds, as the operator
    chart ships them, the ClusterRole names the operator binds that the chart
    does not ship, and whether the identity's role is aggregated. An aggregated
    role's rules are whatever the API server collects from the ClusterRoles it
    selects, so its template's rules would hold nothing."""
    roles = {d["metadata"]["name"]: d for d in operator_chart(SYNC_TEMPLATE)
             if d.get("kind") == "ClusterRole"}
    bound = [go_constant("tenantSyncClusterRole"), go_constant("vclusterSyncClusterRole")]
    unshipped = [n for n in bound if n not in roles]
    role = roles.get(bound[1], {})
    return grants(role.get("rules")), unshipped, "aggregationRule" in role


def reaches_outside_namespace(docs: list[dict]) -> list[str]:
    """Each way the render reaches the host outside what the tenant namespace
    holds, as a sentence.

    A RoleBinding grants inside the namespace it is written to, whichever kind of
    role it names. The Namespace object itself is the one exception: Kubernetes
    authorizes a request for it as one made in that namespace. So a grant on
    namespaces there would let the vcluster lower its own Pod Security level, or
    delete the namespace. A Role is read for such a grant. A binding to a ClusterRole
    is refused whatever that role holds, since its rules need not be in the render.

    An object that names no namespace is installed into the release's."""
    out = []
    for d in docs:
        kind, meta = d["kind"], d["metadata"]
        name, namespace = meta["name"], meta.get("namespace") or NAMESPACE
        ref = d.get("roleRef") or {}
        subjects = ", ".join(f"{s.get('kind')} {s.get('name')}" for s in d.get("subjects") or [])
        binds = f"{kind} {name} grants {ref.get('kind')} {ref.get('name')} to {subjects or 'no subject'}"
        if isinstance(d.get("items"), list):
            out.append(f"{kind} {name} carries a list of items, and Argo CD writes those in its place")
        if kind == "ClusterRoleBinding":
            out.append(f"{binds} across the cluster")
        elif kind == "RoleBinding" and namespace != NAMESPACE:
            out.append(f"{binds} in namespace {namespace}")
        elif kind == "RoleBinding" and ref.get("kind") != "Role":
            out.append(f"{binds}, whose rules may reach the tenant's Namespace object")
        elif namespace != NAMESPACE:
            out.append(f"{kind} {name} is written to namespace {namespace}")
        elif kind == "Role" and any(group in ("", "*") and resource.partition("/")[0] in ("namespaces", "*")
                                    for group, resource, _ in grants(d.get("rules"))):
            out.append(f"Role {name} grants on namespaces, which reaches the tenant's Namespace object")
    return out


def main() -> int:

    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--write", action="store_true",
                    help="rewrite the inventory from this render (review the "
                         "diff first)")
    args = ap.parse_args()

    failed = False

    def fail(line: str, *more: str) -> None:
        """Print a failure, and have the gate exit non-zero for it."""
        nonlocal failed
        failed = True
        print(f"  FAIL  {line}")
        for text in more:
            print(f"        {text}")

    require_binary("helm", "render the vcluster chart")
    require_binary("go", "resolve the operator constants the chart must agree with")

    repo, version = pinned_chart()
    kube_version = cluster_version()
    print("── vcluster chart acceptance ──")
    print(f"  pinned {repo} vcluster@{version}, rendered for Kubernetes {kube_version}")

    with tempfile.TemporaryDirectory() as tmp:
        values = pathlib.Path(tmp) / "values.yaml"
        export_values(values)
        rendered, docs = render(repo, version, values, kube_version)

    print(f"  ok    chart {version} accepts the operator's values "
          f"({len(rendered)} objects)")

    held, unshipped, aggregated = sync_identity_grants()
    host_roles = [d for d in docs if d["kind"] == "Role"]
    installed, unknown = install_grants(docs)
    needed = installed.union(*(grants(d.get("rules")) for d in host_roles))
    missing = sorted(needed - held)
    extra = sorted(held - needed)
    if aggregated:
        fail(f"{SYNC_TEMPLATE}'s vcluster sync ClusterRole has an aggregationRule. The API server",
             "replaces an aggregated role's rules with those of every ClusterRole it selects,",
             "so its rules here would hold the vcluster Application's identity to nothing.")
    if not host_roles:
        fail("the render carries no host Role, so the sync identity's grants cannot be held to it")
    for name in unshipped:
        fail(f"the operator binds ClusterRole {name}, which the chart's {SYNC_TEMPLATE} does not ship")
    for kind in unknown:
        fail(f"the chart renders a {kind}, whose resource KIND_RESOURCES does not name, so the vcluster",
             "Application's sync identity cannot be held to writing it. Name it there.")
    if missing:
        fail("the vcluster Application's sync identity lacks grants the chart needs:",
             *(f"  {group or 'core'} {resource} {verb}" for group, resource, verb in missing),
             "With Argo CD's sync impersonation on, Kubernetes refuses the chart's objects or its host Role,",
             f"and the vcluster never installs. Add them to {SYNC_TEMPLATE}'s vcluster sync ClusterRole.")
    if extra:
        fail("the vcluster Application's sync identity adds grants the chart does not need:",
             *(f"  {group or 'core'} {resource} {verb}" for group, resource, verb in extra),
             f"Remove them from {SYNC_TEMPLATE}'s vcluster sync ClusterRole.")
    if not failed:
        print(f"  ok    the vcluster Application's sync identity holds all {len(needed)} "
              "grants the chart needs, its host Role's among them, and none beyond them")

    fallback = fallback_version()
    if fallback != version:
        fail(f"an operator given no --vcluster-chart-version installs vcluster@{fallback}, which this",
             f"gate does not render. Set the fallback in {MAIN_GO.relative_to(REPO_ROOT)} to {version}.")

    outside = reaches_outside_namespace(docs)
    for reach in outside:
        fail(f"the vcluster reaches the host outside its tenant namespace: {reach}.")
    if outside:
        print("        The vcluster tier's Platform project admits every cluster-scoped kind, because what a")
        print("        tenant writes inside its vcluster stays there. This render ends that. Turn off the")
        print("        value that renders it, or narrow tenantClusterScopedKinds first.")
        if args.write:
            fail(f"{INVENTORY.relative_to(REPO_ROOT)} is left as it was: --write records no such render")
            return 1
    else:
        print("  ok    the vcluster reaches nothing on the host outside its tenant namespace")

    if args.write:
        # Preserve the review record; only the object list is regenerated.
        header = [ln for ln in INVENTORY.read_text().splitlines()
                  if ln.lstrip().startswith("#")] if INVENTORY.exists() else []
        INVENTORY.write_text("\n".join(header + rendered) + "\n")
        print(f"  wrote {INVENTORY.relative_to(REPO_ROOT)}")
        return 1 if failed else 0

    if not INVENTORY.exists():
        sys.exit(f"FAIL  {INVENTORY.relative_to(REPO_ROOT)} is missing — run "
                 f"with --write to create it")

    # `#` lines carry the review record for the current object set — why an
    # object is present, and why an absent one is absent. Kept in this file so
    # the decision sits next to the thing it decided.
    expected = [ln.strip() for ln in INVENTORY.read_text().splitlines()
                if ln.strip() and not ln.lstrip().startswith("#")]
    # Counted, since an object rendered twice is one Argo CD takes the last of.
    dropped = sorted((Counter(expected) - Counter(rendered)).elements())
    added = sorted((Counter(rendered) - Counter(expected)).elements())
    if dropped or added:
        fail("the rendered object set changed:",
             *(f"  DROPPED  {o}" for o in dropped), *(f"  ADDED    {o}" for o in added),
             "A dropped object is the dangerous direction — helm exits 0 and the",
             "isolation tier loses a permission or a resource at sync. Decide whether",
             "the change is correct, then refresh with scripts/check-vcluster-chart.py --write.")
    else:
        print("  ok    rendered object set matches the committed inventory")

    print(f"\nvcluster chart gate {'FAILED' if failed else 'PASSED'}.")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
