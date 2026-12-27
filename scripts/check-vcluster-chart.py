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
    1. reads the pinned chart repo + version out of charts/operator/values.yaml
       — the same pin the operator hands ArgoCD, so the gate cannot drift from
       what ships — and requires it of the version the operator falls back to
       when it is given none (operators/cmd/main.go);
    2. exports the operator's own values through TestExportVClusterValues, which
       calls buildVClusterValues rather than restating it;
    3. renders the chart against them, failing on a non-zero helm exit. It
       renders for the minor of the org's EKS cluster version target, which
       renovate.json states as the range it holds the eval-runner image's
       kubectl to. The chart's templates branch on the cluster's version, so its
       host Role's grants can differ by minor, and helm's own default is the
       Kubernetes its client was built against, which moves with helm;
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
    6. fails a render that grants the vcluster anything on the host outside the
       tenant namespace: a ClusterRoleBinding, or a RoleBinding written to
       another namespace, which the chart's own platform-rbac.yaml can do. The
       vcluster tier's Platform project admits every cluster-scoped kind, on the
       premise that what a tenant writes inside its vcluster stays there, and a
       vcluster granted no more than its own namespace is what makes that true.
       The inventory lists names, not what they grant or where, so --write
       refuses to record such a render.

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

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import require_binary
import tempfile

try:
    import yaml
except ImportError:
    sys.exit("PyYAML required: pip install pyyaml")

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent
OPERATOR_CHART = REPO_ROOT / "charts" / "operator"
CHART_VALUES = OPERATOR_CHART / "values.yaml"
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


def pinned_chart() -> tuple[str, str]:
    """(repoURL, version) as the operator chart declares them."""
    values = yaml.safe_load(CHART_VALUES.read_text())
    chart = (values.get("vcluster") or {}).get("chart") or {}
    repo, version = chart.get("repoURL"), chart.get("version")
    if not repo or not version:
        sys.exit(f"FAIL  {CHART_VALUES.relative_to(REPO_ROOT)} declares no "
                 f"vcluster.chart.repoURL/version")
    return repo, str(version)


def fallback_version() -> str:
    """The chart version the operator installs when --vcluster-chart-version is
    empty, which charts/operator's schema admits."""
    m = re.search(r'^\s*vclusterChartVersion = "([^"]+)"', MAIN_GO.read_text(), re.M)
    if not m:
        sys.exit(f"FAIL  {MAIN_GO.relative_to(REPO_ROOT)} assigns no vclusterChartVersion, so this gate "
                 "cannot tell which chart an operator given no version installs")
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
    """helm template the pinned chart for kube_version; exit non-zero if it
    rejects the values. Returns the (apiVersion, kind, name) lines and the
    rendered objects."""
    try:
        proc = subprocess.run(
            ["helm", "template", RELEASE, "vcluster", "--repo", repo,
             "--version", version, "-n", NAMESPACE, "-f", str(values),
             "--kube-version", kube_version],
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
    proc = subprocess.run(
        ["helm", "template", "eks-agent-platform", str(OPERATOR_CHART), "-s", SYNC_TEMPLATE],
        capture_output=True, text=True,
    )
    if proc.returncode != 0:
        sys.exit(f"FAIL  the operator chart's {SYNC_TEMPLATE} does not render:\n{proc.stderr}")
    roles = {d["metadata"]["name"]: d for d in yaml.safe_load_all(proc.stdout)
             if isinstance(d, dict) and d.get("kind") == "ClusterRole"}
    bound = [go_constant("tenantSyncClusterRole"), go_constant("vclusterSyncClusterRole")]
    unshipped = [n for n in bound if n not in roles]
    role = roles.get(bound[1], {})
    return grants(role.get("rules")), unshipped, "aggregationRule" in role


def grants_outside_namespace(docs: list[dict]) -> list[str]:
    """Each rendered binding that grants something outside the tenant namespace.

    A RoleBinding grants inside the namespace it is written to, even one that
    refers to a ClusterRole, so only a ClusterRoleBinding, or a RoleBinding
    written to another namespace, reaches past the tenant's. An object that names
    no namespace is installed into the release's."""
    out = []
    for d in docs:
        kind, meta = d["kind"], d["metadata"]
        namespace = meta.get("namespace") or NAMESPACE
        if kind == "ClusterRoleBinding":
            where = "across the cluster"
        elif kind == "RoleBinding" and namespace != NAMESPACE:
            where = f"in namespace {namespace}"
        else:
            continue
        ref = d.get("roleRef") or {}
        subjects = ", ".join(f"{s.get('kind')} {s.get('name')}" for s in d.get("subjects") or [])
        out.append(f"{kind} {meta['name']} grants {ref.get('kind')} {ref.get('name')} "
                   f"to {subjects or 'no subject'} {where}")
    return out


def main() -> int:

    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--write", action="store_true",
                    help="rewrite the inventory from this render (review the "
                         "diff first)")
    args = ap.parse_args()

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
    sync_failed = bool(unshipped or missing or extra or unknown or aggregated or not host_roles)
    if aggregated:
        print(f"  FAIL  {SYNC_TEMPLATE}'s vcluster sync ClusterRole has an aggregationRule. The API server")
        print("        replaces an aggregated role's rules with those of every ClusterRole it selects,")
        print("        so its rules here would hold the vcluster Application's identity to nothing.")
    if not host_roles:
        print("  FAIL  the render carries no host Role, so the sync identity's "
              "grants cannot be held to it")
    for name in unshipped:
        print(f"  FAIL  the operator binds ClusterRole {name}, which the chart's "
              f"{SYNC_TEMPLATE} does not ship")
    for kind in unknown:
        print(f"  FAIL  the chart renders a {kind}, whose resource KIND_RESOURCES does not name, "
              "so the vcluster")
        print("        Application's sync identity cannot be held to writing it. Name it there.")
    if missing:
        print("  FAIL  the vcluster Application's sync identity lacks grants the chart needs:")
        for group, resource, verb in missing:
            print(f"          {group or 'core'} {resource} {verb}")
        print("        With Argo CD's sync impersonation on, Kubernetes refuses the chart's "
              "objects or its host Role,")
        print(f"        and the vcluster never installs. Add them to {SYNC_TEMPLATE}'s "
              "vcluster sync ClusterRole.")
    if extra:
        print("  FAIL  the vcluster Application's sync identity adds grants the chart does not need:")
        for group, resource, verb in extra:
            print(f"          {group or 'core'} {resource} {verb}")
        print(f"        Remove them from {SYNC_TEMPLATE}'s vcluster sync ClusterRole.")
    if not sync_failed:
        print(f"  ok    the vcluster Application's sync identity holds all {len(needed)} "
              "grants the chart needs, its host Role's among them, and none beyond them")

    fallback = fallback_version()
    if fallback != version:
        print(f"  FAIL  an operator given no --vcluster-chart-version installs vcluster@{fallback}, which this")
        print(f"        gate does not render. Set the fallback in {MAIN_GO.relative_to(REPO_ROOT)} to {version}.")
        sync_failed = True

    outside = grants_outside_namespace(docs)
    for grant in outside:
        print(f"  FAIL  the vcluster is granted host access outside its tenant namespace: {grant}.")
    if outside:
        print("        The vcluster tier's Platform project admits every cluster-scoped kind, because what a")
        print("        tenant writes inside its vcluster stays there. This grant ends that. Turn off the")
        print("        value that renders it, or narrow tenantClusterScopedKinds first.")
        if args.write:
            print(f"  FAIL  {INVENTORY.relative_to(REPO_ROOT)} is left as it was: --write records no such render")
            return 1
    else:
        print("  ok    the vcluster is granted nothing on the host outside its tenant namespace")
    sync_failed = sync_failed or bool(outside)

    if args.write:
        # Preserve the review record; only the object list is regenerated.
        header = [ln for ln in INVENTORY.read_text().splitlines()
                  if ln.lstrip().startswith("#")] if INVENTORY.exists() else []
        INVENTORY.write_text("\n".join(header + rendered) + "\n")
        print(f"  wrote {INVENTORY.relative_to(REPO_ROOT)}")
        return 1 if sync_failed else 0

    if not INVENTORY.exists():
        sys.exit(f"FAIL  {INVENTORY.relative_to(REPO_ROOT)} is missing — run "
                 f"with --write to create it")

    # `#` lines carry the review record for the current object set — why an
    # object is present, and why an absent one is absent. Kept in this file so
    # the decision sits next to the thing it decided.
    expected = [ln.strip() for ln in INVENTORY.read_text().splitlines()
                if ln.strip() and not ln.lstrip().startswith("#")]
    dropped = [o for o in expected if o not in rendered]
    added = [o for o in rendered if o not in expected]
    if not dropped and not added:
        print("  ok    rendered object set matches the committed inventory")
        if sync_failed:
            print("\nvcluster chart gate FAILED.")
            return 1
        print("\nvcluster chart gate PASSED.")
        return 0

    print("  FAIL  the rendered object set changed:")
    for o in dropped:
        print(f"          DROPPED  {o}")
    for o in added:
        print(f"          ADDED    {o}")
    print("        A dropped object is the dangerous direction — helm exits 0 "
          "and the")
    print("        isolation tier loses a permission or a resource at sync. "
          "Decide whether")
    print("        the change is correct, then refresh with "
          "scripts/check-vcluster-chart.py --write.")
    print("\nvcluster chart gate FAILED.")
    return 1


if __name__ == "__main__":
    sys.exit(main())
