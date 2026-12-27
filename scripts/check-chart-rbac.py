#!/usr/bin/env python3
"""Assert the operator chart's manager ClusterRole and the kubebuilder markers
describe the same permission set, in both directions.

WHY THIS EXISTS

operators/config/rbac/role.yaml IS generated (`make manifests`). The Helm chart's
manager ClusterRole is NOT — it is maintained by hand, while carrying a comment
claiming it was generated. The two drifted, and nothing caught it:

    platform_controller.go declared
        +kubebuilder:rbac:groups="",resources=users,verbs=impersonate
        +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;...

    the chart shipped neither.

The operator could therefore not create the impersonation RBAC its Platform
controller exists to create, its ClusterRole informer never synced, and every
Platform CR hung in phase=Provisioning — on a cluster where every pod was Running
and every ArgoCD Application was Healthy. The failure was invisible to kustomize,
kubeconform, helm lint and trivy, because the manifests were all perfectly valid.
The only thing wrong was that they granted less than the code needs.

A marker is a promise the chart has to keep. This checks that it does — and the
converse, which the first direction alone leaves open: a grant the chart carries
that no marker generates is a permission the operator holds for a reason nothing
in the code records.

Extras are not failures by themselves. A ClusterRole is consumed by more than the
reconcilers — leader election needs a grant no controller declares — so the rule
is that every unmarked grant is ACCOUNTED FOR: either a marker is added, or the
grant is recorded below, verb by verb, with what is known about who needs it. The
recorded verbs are compared against the render, so a verb added to a resource
that already has a record is itself a new grant and fails until the record covers
it. What that forbids is the silent extra.

WHAT GETS RENDERED

Which grants exist is read from the RENDERED chart rather than from the template
text. The template is Helm source; what a cluster receives is the render, and a
grant introduced by a conditional or a partial is invisible to a pattern over the
source.

One render is one cluster, though. The chart is rendered at its defaults and once
more for each boolean in values.yaml with that boolean flipped, and the set of
booleans is read out of values.yaml, so a toggle added to the chart enters the
matrix without being named here.

HOLDS: a grant that one boolean away from the defaults reaches is seen, in
whichever direction that boolean moves. The two directions read different sides
of the matrix. A marked permission has to be in the INTERSECTION, because the
operator relies on it and a role that carries it in some clusters and not others
is the drift this gate exists to catch. An unmarked grant has to be accounted for
if it appears in the UNION, because one cluster receiving it is enough.

DOES NOT HOLD: a grant that needs two booleans away from their defaults at once,
and a grant behind a value that is not a boolean — a name, a count, a list. Both
would be rendered by a matrix this does not build.

WHICH ROLE IS READ

The role is found by name: each render must contain exactly one ClusterRole whose
name carries `manager`, and two is a failure naming both. Reading the first match
would compare one role and stay silent about the rest, so a second role bound to
the operator could grant anything and a role sorting ahead of the real one would
be read in its place — reporting every permission the real role holds as missing.

DOES NOT HOLD: a ClusterRole bound to the operator under a name carrying no
`manager`. Its grants are outside what this compares. Closing that means deriving
the role from the binding graph — which ServiceAccount the Deployment runs as,
and which roles are bound to it — rather than from a name.

Compares at (apiGroup, resource, verb, resourceName) granularity rather than
per-rule, because the two files legitimately group resources differently — only
the effective permission set has to match. A rule naming no resourceNames grants
every name, so a chart rule that drops a marker's resourceNames is an extra grant
the record must account for, and one naming fewer than the marker is a missing
one. Without the name, `bind` on two ClusterRoles and `bind` on every ClusterRole,
cluster-admin included, read as the same grant.

THE TENANT SYNC ROLES

templates/tenant-sync-rbac.yaml ships what each Platform's Argo CD sync
identities hold, and says what the tenant's leaves out. Each role the operator
binds (the two names platform_sync_identity.go declares) is read the way the
cluster will read it: an aggregated one as every rendered ClusterRole it selects,
so a role labelled into the tenant's is caught the same way as a widened base
role. Neither may hold escalate, bind, impersonate, a wildcard, a group the
AppProject denies (read from tenantDeniedNamespacedKinds), ResourceQuota,
LimitRange, DaemonSets or any External Secrets kind. The tenant role, bound on
the namespace tier, also may not reach into another pod: no exec, attach, port-forward
or ephemeral containers, and no Pod update or patch, which could replace a pod's
image. The vcluster Application's role holds exec as the vcluster chart's host
Role does, and its exact grants are scripts/check-vcluster-chart.py's to hold.
The chart may bind neither role. The operator binds each in one tenant namespace
at a time, and a binding the chart ships would grant it outside them.

Exits non-zero and names every uncovered permission.
"""
import argparse
import fnmatch
import re
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from _tooling import require_binary

try:
    import yaml
except ImportError:
    sys.exit("PyYAML required: pip install pyyaml")

ROOT = Path(__file__).resolve().parent.parent
GENERATED = ROOT / "operators" / "config" / "rbac" / "role.yaml"
CHART_DIR = ROOT / "charts" / "operator"
CHART = CHART_DIR / "templates" / "rbac.yaml"
VALUES = CHART_DIR / "values.yaml"
CONTROLLER = ROOT / "operators" / "internal" / "controller"
SYNC_IDENTITY_GO = CONTROLLER / "platform_sync_identity.go"
RECONCILE_GO = CONTROLLER / "platform_reconcile.go"

# A rule that names no resourceNames grants every name of its resources.
ANY_NAME = "*"

# What a sync identity the operator binds on the host never holds.
NEVER_VERBS = {"*", "escalate", "bind", "impersonate"}
OPERATOR_OWNED = {("", "resourcequotas"), ("", "limitranges")}
# Each External Secrets kind reaches Secrets Manager with the External Secrets
# controller's own role, so any of them in a tenant's hands reaches secrets
# outside the tenant's own. Its generators sit in groups under the same domain.
EXTERNAL_SECRETS = "external-secrets.io"
# What the tenant role never holds: a way into another pod.
INTO_ANOTHER_POD = {("", "pods/exec"), ("", "pods/attach"), ("", "pods/portforward"),
                    ("", "pods/ephemeralcontainers")}


# Grants the rendered manager ClusterRole carries that no kubebuilder marker
# generates, keyed by (apiGroup, resource) and holding the verbs each covers
# alongside what is known about them.
#
# This is a record, not an approval. Every entry below was searched for in the
# operator's own source and found unused; whether something OUTSIDE this repo
# depends on the role — the landing zone, or a gitops sync that reuses it — is
# not answerable from here, which is why they are recorded rather than removed.
# A verb set narrower than the code needs breaks the operator loudly; one wider
# breaks nothing until it is used by something nobody expected.
#
# The verbs are the record's content and are checked: a verb the render carries
# that the entry does not list is unaccounted for, and a verb the entry lists
# that no render carries is stale.
UNMARKED_GRANTS = {
    ("", "configmaps"): (
        "create delete get list patch update watch",
        "On top of the get of argocd-cm a marker does generate, which reads whether Argo CD's sync "
        "impersonation is on. The operator makes no other ConfigMap API call. "
        "corev1.ResourceConfigMaps is a ResourceQuota quantity name, and the remaining mentions are "
        "comments, one of them recording that the operator embeds a template rather than reading "
        "a chart-installed ConfigMap. Nothing in this repo breaks without the rest.",
    ),
    ("", "events"): (
        "delete get list update watch",
        "On top of the create;patch a marker does generate. The event recorder the manager builds "
        "emits events; it reads and removes none. Nothing in this repo breaks without the five.",
    ),
    ("apps", "statefulsets"): (
        "create delete get list patch update watch",
        "The vcluster control plane is a StatefulSet, and the vcluster Helm release creates it "
        "under its own identity — the operator names the workload only in a label selector and "
        "never touches the API type. Nothing in this repo breaks without it.",
    ),
    ("argoproj.io", "analysisruns"): (
        "create delete patch update",
        "On top of the get;list;watch a marker generates. The operator exposes a metric an "
        "AnalysisTemplate reads; it writes no analysis object.",
    ),
    ("argoproj.io", "analysistemplates"): (
        "create delete patch update",
        "On top of the get;list;watch a marker generates. Same reason: the templates are installed "
        "by the eval-runtime component, not by the operator.",
    ),
    ("agents.nanohype.dev", "agentfleets"): (
        "create delete",
        "The operator reconciles fleets and creates or deletes none.",
    ),
    ("agents.nanohype.dev", "agentsandboxes"): (
        "create",
        "Deletion IS marked — the TTL collector deletes a finished sandbox — but nothing in the "
        "operator creates one; sandboxes are pushed in by a dispatcher.",
    ),
    ("agents.nanohype.dev", "modelgateways"): (
        "create delete",
        "Reconciled, never created or deleted by the operator.",
    ),
    ("agents.nanohype.dev", "sandboxpools"): (
        "create delete",
        "Reconciled, never created or deleted by the operator.",
    ),
    ("governance.nanohype.dev", "budgetpolicies"): (
        "create delete",
        "Reconciled, never created or deleted by the operator.",
    ),
    ("governance.nanohype.dev", "evalsuites"): (
        "create delete",
        "Reconciled, never created or deleted by the operator.",
    ),
    ("governance.nanohype.dev", "slopolicies"): (
        "create delete",
        "Reconciled, never created or deleted by the operator.",
    ),
    ("platform.nanohype.dev", "platforms"): (
        "create delete",
        "Reconciled, never created or deleted by the operator.",
    ),
    ("platform.nanohype.dev", "tenants"): (
        "create delete",
        "Reconciled, never created or deleted by the operator.",
    ),
}


def recorded_verbs(group, resource):
    entry = UNMARKED_GRANTS.get((group, resource))
    return set(entry[0].split()) if entry else set()


def grants(rules):
    """Expand rules to the set of (group, resource, verb, name) they permit. A rule
    naming no resourceNames permits every name, recorded as ANY_NAME."""
    out = set()
    for rule in rules or []:
        names = rule.get("resourceNames") or [ANY_NAME]
        for group in rule.get("apiGroups", []):
            for resource in rule.get("resources", []):
                for verb in rule.get("verbs", []):
                    for name in names:
                        out.add((group, resource, verb, name))
    return out


def covered(grant, held):
    """Whether held permits grant: on the same name, or on every name."""
    return grant in held or (*grant[:3], ANY_NAME) in held


def named(name):
    return "" if name == ANY_NAME else f" (resourceNames {name})"


def boolean_settings():
    """Every boolean leaf in values.yaml, as a dotted path and its default."""
    found = []

    def walk(node, path):
        if isinstance(node, dict):
            for key, child in node.items():
                walk(child, path + [key])
        elif isinstance(node, bool):
            found.append((".".join(path), node))

    walk(yaml.safe_load(VALUES.read_text()), [])
    return sorted(found)


def render_docs(overrides):
    """helm template the operator chart and return every object it renders."""
    argv = ["helm", "template", "rbac-check", str(CHART_DIR)]
    for path, value in overrides:
        argv += ["--set", f"{path}={str(value).lower()}"]
    out = subprocess.run(argv, capture_output=True, text=True, timeout=180)
    if out.returncode != 0:
        sys.exit(f"helm template failed, so there is no rendered role to read:\n{out.stderr.strip()}")
    return [doc for doc in yaml.safe_load_all(out.stdout) if doc]


def manager_rules(docs, label):
    """The manager ClusterRole's rules in one render of the operator chart.

    Every match is collected and exactly one is required. Returning the first hit
    reads one role and says nothing about the others: a second ClusterRole the
    operator is bound to carries grants this comparison never sees, and one that
    sorts ahead of the real role is read in its place, which reports the real
    role's whole permission set as missing.
    """
    matches = [
        doc for doc in docs
        if doc.get("kind") == "ClusterRole" and "manager" in str(doc["metadata"]["name"])
    ]
    if len(matches) != 1:
        named = ", ".join(sorted(str(doc["metadata"]["name"]) for doc in matches)) or "none"
        sys.exit(
            f"{len(matches)} ClusterRoles in this render are named as the manager role, and this "
            f"compares one: {named}. Rendered with {label}."
        )
    return matches[0].get("rules", [])


def go_constant(name):
    """A string constant platform_sync_identity.go declares."""
    m = re.search(rf'^\s*{name}\s*=\s*"([^"]+)"', SYNC_IDENTITY_GO.read_text(), re.M)
    if not m:
        sys.exit(f"{SYNC_IDENTITY_GO.relative_to(ROOT)} declares no {name}, so the tenant sync roles "
                 "cannot be found")
    return m.group(1)


def denied_groups():
    """The API group patterns tenantDeniedNamespacedKinds has the AppProject
    deny. Argo CD matches each as a glob, so "*.example.io" denies every group
    under example.io and not example.io itself."""
    m = re.search(r"^func tenantDeniedNamespacedKinds\(\) \[\]interface\{\} \{\n(.*?)^\}",
                  RECONCILE_GO.read_text(), re.M | re.S)
    groups = set(re.findall(r'"group":\s*"([^"]+)"', m.group(1))) if m else set()
    if not groups:
        sys.exit(f"{RECONCILE_GO.relative_to(ROOT)}: tenantDeniedNamespacedKinds names no group, so the "
                 "tenant sync roles cannot be held out of the denied ones")
    return groups


def role_grants(roles, name):
    """What the ClusterRole `name` holds: its own rules, or for an aggregated one
    the rules of every rendered ClusterRole its aggregationRule selects. None
    when the render lacks it."""
    role = roles.get(name)
    if role is None:
        return None
    if role.get("aggregationRule") is None:
        return grants(role.get("rules"))
    selectors = [s.get("matchLabels") or {} for s in
                 (role.get("aggregationRule") or {}).get("clusterRoleSelectors", [])]
    held = set()
    for other in roles.values():
        labels = other["metadata"].get("labels") or {}
        if any(sel and all(labels.get(k) == v for k, v in sel.items()) for sel in selectors):
            held |= grants(other.get("rules"))
    return held


def left_out(group, resource, verb, denied, tenant):
    """Why a sync role's grant is one tenant-sync-rbac.yaml leaves out, or None."""
    if verb in NEVER_VERBS:
        return f"{verb} lets a sync grant or act past the role"
    if "*" in (group, resource):
        return "a wildcard grants kinds the role does not list"
    if any(fnmatch.fnmatchcase(group, pattern) for pattern in denied):
        return "the AppProject denies this group"
    if (group, resource) in OPERATOR_OWNED:
        return "the operator owns it"
    if group == EXTERNAL_SECRETS or group.endswith("." + EXTERNAL_SECRETS):
        return "the External Secrets controller reaches Secrets Manager with its own role, past the tenant's secrets"
    if (group, resource) == ("apps", "daemonsets"):
        return "it places a tenant pod on every node"
    if tenant and (group, resource) in INTO_ANOTHER_POD:
        return "it reaches into another pod"
    if tenant and (group, resource) == ("", "pods") and verb in ("update", "patch"):
        return "it can replace another pod's image"
    return None


def tenant_sync_violations(docs):
    """Each grant a sync role the operator binds holds that tenant-sync-rbac.yaml leaves out,
    and each binding of one that the chart ships."""
    roles = {doc["metadata"]["name"]: doc for doc in docs if doc.get("kind") == "ClusterRole"}
    denied = denied_groups()
    found = []
    for role, constant, tenant in (("the tenant sync role", "tenantSyncClusterRole", True),
                                   ("the vcluster sync role", "vclusterSyncClusterRole", False)):
        name = go_constant(constant)
        held = role_grants(roles, name)
        if not held:
            found.append(f"{role}, {name}, is not rendered, or holds no rules")
            continue
        for group, resource, verb, rname in sorted(held):
            why = left_out(group, resource, verb, denied, tenant)
            if why:
                found.append(f"{role}, {name}: {group or '(core)'} {resource} {verb}{named(rname)}: {why}")
        found += [f"{role}, {name}: {doc['kind']} {doc['metadata']['name']} binds it: only the operator does, "
                  "in one tenant namespace at a time"
                  for doc in docs if (doc.get("roleRef") or {}).get("name") == name]
    return found


def render_matrix():
    """The defaults, and each boolean in values.yaml flipped away from them."""
    matrix = [("the chart's defaults", [])]
    for path, default in boolean_settings():
        matrix.append((f"{path}={str(not default).lower()}", [(path, not default)]))
    return matrix


def main():
    for p in (GENERATED, CHART, VALUES):
        if not p.exists():
            sys.exit(f"missing: {p}")

    generated = grants(yaml.safe_load(GENERATED.read_text()).get("rules"))
    renders = {label: render_docs(overrides) for label, overrides in render_matrix()}
    rendered = {label: grants(manager_rules(docs, label)) for label, docs in renders.items()}
    any_render = set.union(*rendered.values())

    missing = sorted(g for g in generated if not all(covered(g, carried) for carried in rendered.values()))
    if missing:
        print(f"✗ the chart's manager ClusterRole is missing {len(missing)} permission(s)")
        print("  that controller-gen generates from the kubebuilder markers:\n")
        for grant in missing:
            group, resource, verb, name = grant
            absent = [label for label, carried in rendered.items() if not covered(grant, carried)]
            print(f"    {group or '(core)':32} {resource:28} {verb}{named(name)}")
            print(f"      absent under: {', '.join(absent)}")
        print("\n  The operator will fail at runtime on exactly these. Add them to")
        print(f"  {CHART.relative_to(ROOT)} — a kubebuilder marker is a promise the chart has to keep,")
        print("  in every cluster the chart can render, not in some of them.")
        return 1

    unmarked = sorted(g for g in any_render if not covered(g, generated))
    unaccounted = [t for t in unmarked if t[2] not in recorded_verbs(t[0], t[1])]
    if unaccounted:
        print(f"✗ the chart's manager ClusterRole carries {len(unaccounted)} grant(s) that no")
        print("  kubebuilder marker generates and nothing accounts for:\n")
        for group, resource, verb, name in unaccounted:
            known = recorded_verbs(group, resource)
            note = f"(recorded for {'/'.join(sorted(known))}, not {verb})" if known else ""
            print(f"    {group or '(core)':32} {resource:28} {verb:12}{named(name)} {note}")
        print("\n  A grant the code does not ask for is one nobody can remove safely later,")
        print("  because nothing records why it is there. Either declare it with a marker")
        print("  beside the code that needs it, or record it in UNMARKED_GRANTS with the")
        print("  verbs it permits and who is known to rely on it.")
        return 1

    carried = {}
    for group, resource, verb, _ in unmarked:
        carried.setdefault((group, resource), set()).add(verb)
    stale = sorted(
        (group, resource, verb)
        for (group, resource), (verbs, _) in UNMARKED_GRANTS.items()
        for verb in set(verbs.split()) - carried.get((group, resource), set())
    )
    if stale:
        print(f"✗ {len(stale)} recorded unmarked verb(s) are in no render of the role:\n")
        for group, resource, verb in stale:
            print(f"    {group or '(core)':32} {resource:28} {verb}")
        print("\n  Delete the verb, and the entry with its last verb, rather than leaving a")
        print("  record of a grant nothing carries.")
        return 1

    left = sorted({line for docs in renders.values() for line in tenant_sync_violations(docs)})
    if left:
        print(f"✗ the tenant sync roles carry {len(left)} grant(s) or binding(s) that")
        print("  templates/tenant-sync-rbac.yaml leaves out:\n")
        for line in left:
            print(f"    {line}")
        print("\n  Each Platform's Argo CD syncs run as these once impersonation is on, and every Role")
        print("  a tenant ships is held within them. Remove the grant, the label that selects it, or the")
        print("  binding.")
        return 1

    print(f"✓ chart covers all {len(generated)} generated permissions in every one of "
          f"{len(rendered)} render(s), all {len(unmarked)} unmarked grant(s) are accounted for, "
          "and the tenant sync roles hold nothing they leave out")
    return 0


# Argument parsing is strict on purpose: a gate that ignores argv cannot tell a
# renamed flag from a correct one, so a CI step naming a mode this script does
# not have would keep exiting 0. scripts/check-gates.py asserts this for every
# gate here.
def _parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    # This gate takes no arguments; argparse rejects anything passed.
    return ap.parse_args()


if __name__ == "__main__":
    _parse_args()
    require_binary("helm", "render the chart whose ClusterRole this reads")
    sys.exit(main())
