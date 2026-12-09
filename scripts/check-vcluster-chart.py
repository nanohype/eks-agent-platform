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
       what ships;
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
    5. holds the vcluster tier's Argo CD sync identity to the render. Once Argo
       CD's sync impersonation is on, the Platform's vcluster Application syncs
       as that identity, and Kubernetes refuses the chart's host Role unless the
       identity already holds every grant in it. So every grant the rendered Role
       carries must be in the operator chart's
       eks-agent-platform-tenant-sync-vcluster, as its aggregation selects it,
       and the ClusterRoles the operator binds must be the ones the chart ships.
       The direction back holds too: what the vcluster tier adds beyond the
       namespace tier's eks-agent-platform-tenant-sync must be grants of the
       rendered Role, so the tier holds no more than its syncer needs.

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


def sync_identity_grants() -> tuple[set[tuple[str, str, str]], set[tuple[str, str, str]], list[str]]:
    """The grants the vcluster tier's sync identity holds, as the operator chart
    ships them: every ClusterRole its aggregated ClusterRole selects. Also returns
    the grants of the ClusterRoles it selects that the namespace tier's does not,
    which is what the vcluster tier adds, and the ClusterRole names the operator
    binds that the chart does not ship."""
    proc = subprocess.run(
        ["helm", "template", "eks-agent-platform", str(OPERATOR_CHART), "-s", SYNC_TEMPLATE],
        capture_output=True, text=True,
    )
    if proc.returncode != 0:
        sys.exit(f"FAIL  the operator chart's {SYNC_TEMPLATE} does not render:\n{proc.stderr}")
    roles = {d["metadata"]["name"]: d for d in yaml.safe_load_all(proc.stdout)
             if isinstance(d, dict) and d.get("kind") == "ClusterRole"}
    bound = [go_constant("tenantSyncClusterRole"), go_constant("tenantSyncVClusterClusterRole")]
    unshipped = [n for n in bound if n not in roles]

    def selected(name: str) -> list[str]:
        selectors = [s.get("matchLabels", {}) for s in
                     (roles.get(name, {}).get("aggregationRule") or {}).get("clusterRoleSelectors", [])]
        return [other for other, role in roles.items()
                if any(sel and all((role["metadata"].get("labels") or {}).get(k) == v for k, v in sel.items())
                       for sel in selectors)]

    namespace_tier = set(selected(bound[0]))
    held: set[tuple[str, str, str]] = set()
    added: set[tuple[str, str, str]] = set()
    for name in selected(bound[1]):
        held |= grants(roles[name].get("rules"))
        if name not in namespace_tier:
            added |= grants(roles[name].get("rules"))
    return held, added, unshipped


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

    held, added, unshipped = sync_identity_grants()
    host_roles = [d for d in docs if d["kind"] == "Role"]
    needed = set().union(*(grants(d.get("rules")) for d in host_roles)) if host_roles else set()
    missing = sorted(needed - held)
    extra = sorted(added - needed)
    sync_failed = bool(unshipped or missing or extra or not host_roles)
    if not host_roles:
        print("  FAIL  the render carries no host Role, so the sync identity's "
              "grants cannot be held to it")
    for name in unshipped:
        print(f"  FAIL  the operator binds ClusterRole {name}, which the chart's "
              f"{SYNC_TEMPLATE} does not ship")
    if missing:
        print("  FAIL  the vcluster tier's sync identity lacks grants the chart's "
              "host Role carries:")
        for group, resource, verb in missing:
            print(f"          {group or 'core'} {resource} {verb}")
        print("        With Argo CD's sync impersonation on, Kubernetes refuses that "
              "Role, and the vcluster")
        print(f"        never installs. Add them to {SYNC_TEMPLATE}'s vcluster-syncer "
              "ClusterRole.")
    if extra:
        print("  FAIL  the vcluster tier adds grants the chart's host Role does not carry:")
        for group, resource, verb in extra:
            print(f"          {group or 'core'} {resource} {verb}")
        print("        Every Application aimed at the host namespace on that tier holds them. "
              "Remove them from")
        print(f"        {SYNC_TEMPLATE}'s vcluster-syncer ClusterRole.")
    if not sync_failed:
        print(f"  ok    the vcluster tier's sync identity holds all {len(needed)} "
              "grants of the chart's host Role, and adds none beyond them")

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
