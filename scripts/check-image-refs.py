#!/usr/bin/env python3
"""Every image this chart names must be one a registry can serve.

The failure this exists for: `charts/operator/Chart.yaml` declared
`appVersion: 0.4.0` for eighty commits while GHCR's newest operator tag was
`0.3.2`, and `values.yaml` pinned `eval-runner:0.1.0` against a GHCR package
that did not exist at all. The `addons-agent-operator` ApplicationSet renders
this chart from `main` with `image.tag: ""` — which resolves to appVersion — so
any cluster syncing it got ImagePullBackOff on the operator itself. Nothing the
operator reconciles would have run.

Nothing caught it because every gate here reads the chart against itself:
helm lint is happy, the values are well-formed, the templates render, the tag
is a valid string. The one question none of them asks is whether the thing on
the other end of the reference exists.

The references: the operator's own (repository + tag, falling back to
appVersion the way the template does), the image blocks in values.yaml, the
literal `image:` lines in the files/ trees the chart ships verbatim, and the
image constants compiled into the operator. A files/ literal that a template
rewrites at render is a placeholder, not a reference: the eval-runner literal
in the Argo WorkflowTemplate renders as values.yaml's evalRuntime.image, which
is collected as an image block.

What this checks, in two halves:

  Offline (--offline). The references against each other, which is a fact
  about the commit, so ci.yaml runs it on every pull request:
    * each names its release by an explicit tag that is not `latest`;
    * the operator's tag in values.yaml is empty, so the template uses
      appVersion, or equal to appVersion;
    * each image repository is named at one version.

  Registry (no flag). The offline checks, then every reference resolved in its
  registry. That answer is a fact about the world rather than the commit, so it
  gates no merge: image-refs-registry.yaml runs it on each push to main and
  weekly, and chart-drift.yaml weekly.

Third-party references (amazon/aws-cli, upstream sidecars) are checked too:
a pin nobody publishes any more fails the same way an unreleased one does.

Usage:
    scripts/check-image-refs.py --offline  # the references against each other
    scripts/check-image-refs.py            # those, then each against its registry
    scripts/check-image-refs.py --list     # also print every reference examined
"""

from __future__ import annotations

import argparse

import re
import subprocess
import pathlib
import sys
from typing import NamedTuple

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import EXIT_CANNOT_EVALUATE
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CHART = ROOT / "charts" / "operator"
OPERATORS = ROOT / "operators"

# Image references the operator compiles in rather than reading from the chart.
# A Go constant is invisible to every chart-shaped check, which is how
# `sandbox-worker:0.1.0` came to be the default the reconciler applies to every
# SandboxPool while the package had never been published — no chart names it, so
# nothing ever asked the registry about it.
#
# Anchored on the registry rather than on a variable name, so a second one added
# later is caught without editing a list. It requires no tag: a constant that
# names none is still a reference, one that names no release, and requiring the
# colon here would hide exactly that one from the check.
GO_IMAGE_REF = re.compile(r'"(ghcr\.io/[^"\s]+)"')

# How a template pulls in a files/ tree, and the string rewrites it applies on
# the way out.
FILES_GET = re.compile(r'\.Files\.Get\s+"([^"]+)"')
REPLACE = re.compile(r'\breplace\s+"([^"]+)"')

# References that genuinely do not resolve, each with the reason and what
# closing it means. A ledger of known gaps, not a mute button: every entry is
# printed loudly on each run, and an entry whose image HAS been published fails
# the check, so it cannot outlive the gap it records.
#
# Keep it empty when you can. An unargued entry turns this gate into a list of
# things it has agreed not to look at.
UNPUBLISHED_BY_DESIGN: dict[str, str] = {}


def sh(*args: str) -> tuple[int, str]:
    p = subprocess.run(args, capture_output=True, text=True)
    return p.returncode, (p.stdout + p.stderr).strip()


def scalar(text: str, key: str) -> str | None:
    """Top-level-ish scalar lookup. Deliberately not a YAML parse.

    values.yaml and Chart.yaml here are hand-written with comments that carry
    meaning; a round-trip through a loader would work but pulling two strings
    out is not worth the dependency, and the patterns are anchored enough that
    a near-miss fails loudly rather than silently matching the wrong key.
    """
    m = re.search(rf"^\s*{re.escape(key)}:\s*\"?([^\"\n#]*)\"?\s*(?:#.*)?$", text, re.M)
    return m.group(1).strip() if m else None


def line_of(text: str, offset: int) -> int:
    return text.count("\n", 0, offset) + 1


def split_ref(ref: str) -> tuple[str, str, str]:
    """(repository, tag, digest). A colon before the last slash is a registry
    port, not a tag, so `localhost:5000/img` names no tag."""
    name, _, digest = ref.partition("@")
    slash, colon = name.rfind("/"), name.rfind(":")
    if colon > slash:
        return name[:colon], name[colon + 1 :], digest
    return name, "", digest


class OperatorImage(NamedTuple):
    repository: str
    tag: str  # as values.yaml writes it; empty means appVersion
    app_version: str
    where: str


def operator_image() -> OperatorImage:
    chart_yaml = (CHART / "Chart.yaml").read_text()
    values_yaml = (CHART / "values.yaml").read_text()

    app_version = scalar(chart_yaml, "appVersion")
    if not app_version:
        print("could not read appVersion from charts/operator/Chart.yaml", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)

    block = re.search(r"^image:\n((?:\s+.*\n)+)", values_yaml, re.M)
    if not block:
        print("could not find the top-level image: block in values.yaml", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    repo = scalar(block.group(1), "repository")
    if not repo:
        print("could not read the operator image repository from values.yaml", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    return OperatorImage(
        repository=repo,
        tag=scalar(block.group(1), "tag") or "",
        app_version=app_version,
        where=f"charts/operator/values.yaml:{line_of(values_yaml, block.start())}",
    )


def rewritten_literals() -> dict[str, set[str]]:
    """files/ path, relative to the chart -> the literals a template replaces in it."""
    out: dict[str, set[str]] = {}
    for tpl in sorted((CHART / "templates").rglob("*")):
        if not tpl.is_file():
            continue
        text = tpl.read_text()
        replaced = set(REPLACE.findall(text))
        for got in FILES_GET.findall(text):
            out.setdefault(got, set()).update(replaced)
    return out


def chart_images() -> list[tuple[str, str]]:
    """(where, ref) for every place the chart or the operator names an image.

    A reference named in several places appears once per place.
    """
    refs: list[tuple[str, str]] = []

    values_yaml = (CHART / "values.yaml").read_text()

    # The operator's own image. `tag: ""` means "use appVersion" — the same
    # fallback templates/_helpers.tpl applies — so an appVersion bumped ahead
    # of a release is a reference to something that does not exist.
    op = operator_image()
    refs.append((op.where, f"{op.repository}:{op.tag or op.app_version}"))

    # Nested image blocks — evalRuntime today, anything added later for free.
    # A block with a repository and no tag still renders a reference, one that
    # names no release, so it is collected rather than passed over.
    for m in re.finditer(r"^(\s+)image:\n((?:\1\s+.*\n)+)", values_yaml, re.M):
        nested = m.group(2)
        nrepo = scalar(nested, "repository")
        ntag = scalar(nested, "tag")
        if nrepo:
            where = f"charts/operator/values.yaml:{line_of(values_yaml, m.end(1))}"
            refs.append((where, f"{nrepo}:{ntag}" if ntag else nrepo))

    # Literal image: lines in the files/ trees the chart ships verbatim (the
    # Argo WorkflowTemplate). A literal that a template rewrites whole is a
    # placeholder, not a reference: templates/eval-runtime/workflowtemplate.yaml
    # replaces the eval-runner literal with values.yaml's evalRuntime.image,
    # collected above. Counting the placeholder asked GHCR about an image no
    # cluster runs, and named eval-runner at a second version. A literal the
    # rewrite stops matching renders as written, so it is collected as a
    # reference like any other.
    rewritten = rewritten_literals()
    for path in sorted((CHART / "files").rglob("*.yaml")):
        placeholders = rewritten.get(str(path.relative_to(CHART)), set())
        for i, line in enumerate(path.read_text().splitlines(), 1):
            m = re.match(r"^\s*image:\s*\"?([^\s\"#]+)\"?", line)
            if m and "{{" not in m.group(1) and m.group(1) not in placeholders:
                rel = path.relative_to(ROOT)
                refs.append((f"{rel}:{i}", m.group(1)))

    # Image references compiled into the operator. These reach a cluster with no
    # chart involved — the SandboxPool reconciler applies its default to every
    # pool that does not override it — so a chart-shaped check cannot see them,
    # and did not.
    go_refs = 0
    for path in sorted(OPERATORS.rglob("*.go")):
        if path.name.endswith("_test.go"):
            continue
        for i, line in enumerate(path.read_text().splitlines(), 1):
            for m in GO_IMAGE_REF.finditer(line):
                go_refs += 1
                refs.append((f"{path.relative_to(ROOT)}:{i}", m.group(1)))
    if go_refs == 0:
        # The operator has always compiled in at least one image reference. Zero
        # means the pattern stopped matching, not that the class went away — and
        # a silently-empty source is how this check would go back to being blind
        # to exactly what it was widened for.
        print("could not find any ghcr.io image reference in operators/**.go — the",
              file=sys.stderr)
        print("Go source scan matched nothing, so it is asserting nothing.", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)

    return refs


def disagreements(named_at: dict[str, list[str]]) -> list[tuple[str, list[str], str]]:
    """(finding, places, what to do) for each reference the tree contradicts."""
    found: list[tuple[str, list[str], str]] = []

    for ref, places in named_at.items():
        tag = split_ref(ref)[1]
        if not tag or tag == "latest":
            found.append((
                f"{ref} names no release",
                places,
                "with no tag, or tagged latest, it runs whatever was pushed last; pin the "
                "release's tag",
            ))

    op = operator_image()
    if op.tag and op.tag != op.app_version:
        found.append((
            f"{op.repository}:{op.tag} is not appVersion {op.app_version}",
            [op.where],
            "the chart would run an operator other than the release Chart.yaml names; "
            'leave the tag "" so the template uses appVersion',
        ))

    versions: dict[str, list[str]] = {}
    for ref in named_at:
        versions.setdefault(split_ref(ref)[0], []).append(ref)
    for repo, refs in versions.items():
        if len(refs) > 1:
            found.append((
                f"{repo} is named at {len(refs)} versions",
                [f"{ref}  {where}" for ref in refs for where in named_at[ref]],
                "a release moved one pin and missed the rest. Where one is a files/ literal, "
                "the template's rewrite no longer matches it, and that step runs the literal",
            ))
    return found


def resolves(ref: str) -> tuple[bool, str]:
    """Ask a registry whether the reference is servable.

    `docker manifest inspect` is the check that matches what a kubelet does —
    it resolves the tag to a manifest. It needs no local pull and works
    unauthenticated against public GHCR and Docker Hub; in CI the workflow's
    GITHUB_TOKEN covers private packages via a prior docker login.
    """
    code, out = sh("docker", "manifest", "inspect", ref)
    if code == 0:
        return True, ""
    first = out.splitlines()[0] if out else "no output"
    return False, first


def main(args: argparse.Namespace) -> int:
    show = args.list
    refs = chart_images()
    if not refs:
        print("no image references found — the collector is broken, not the chart", file=sys.stderr)
        return EXIT_CANNOT_EVALUATE

    # Same ref in five workflow steps is one question for the registry.
    named_at: dict[str, list[str]] = {}
    for where, ref in refs:
        named_at.setdefault(ref, []).append(where)

    if show and args.offline:
        for ref, places in named_at.items():
            print(f"      {ref}")
            for where in places:
                print(f"        {where}")
        print()

    found = disagreements(named_at)
    if found:
        print("these image references contradict the tree:")
        for finding, places, fix in found:
            print(f"  {finding}")
            for where in places:
                print(f"    {where}")
            print(f"    {fix}")
        return 1

    if args.offline:
        # The commit-controlled half ends here. Reaching a registry is the part
        # that is not about this commit, so it runs after the merge instead.
        print(f"✓ {len(named_at)} image reference(s), each at one pinned release, the operator's "
              "at appVersion (offline; registry not consulted)")
        return 0

    failures: list[tuple[str, str, str]] = []
    known: list[tuple[str, str]] = []
    for ref, places in named_at.items():
        where = places[0]
        ok, why = resolves(ref)
        excused = not ok and ref in UNPUBLISHED_BY_DESIGN
        if show or (not ok and not excused):
            print(f"{'ok  ' if ok else 'FAIL'}  {ref}\n        {where}" + ("" if ok else f"\n        {why}"))
        if ok:
            if ref in UNPUBLISHED_BY_DESIGN:
                # Publishing it is what retires the entry. A stale one left
                # behind would let the next unpublished image inherit a pass.
                print(f"FAIL  {ref} resolves, but UNPUBLISHED_BY_DESIGN still excuses it.")
                print("      Delete the entry — the gap it recorded is closed.")
                failures.append((where, ref, "stale exception"))
            continue
        if excused:
            known.append((ref, UNPUBLISHED_BY_DESIGN[ref]))
            continue
        failures.append((where, ref, why))

    if known:
        print()
        print("KNOWN GAPS — these do not resolve, and that is recorded rather than fixed:")
        for ref, why in known:
            print(f"  {ref}")
            for line in why.strip().splitlines():
                print(f"    {line.strip()}")

    if failures:
        print()
        print("these image references do not resolve:")
        for where, ref, why in failures:
            print(f"  {ref}")
            print(f"    named at {where}")
            print(f"    registry said: {why}")
        print()
        print("A chart that names an unpublished image renders and lints clean, and then")
        print("ImagePullBackOffs in every cluster the ApplicationSet syncs it to. If this is")
        print("the operator's own appVersion, the release tag was never cut — push")
        print("operator-v<appVersion> (release-on-merge should have done it; see release.yaml).")
        return 1

    if known:
        print()
        print(f"✓ {len(named_at) - len(known)} of {len(named_at)} image references resolve; "
              f"{len(known)} recorded above as a known gap")
    else:
        print(f"✓ all {len(named_at)} image references resolve")
    return 0



# Argument parsing is strict on purpose: a gate that ignores argv cannot tell a
# renamed flag from a correct one, so a CI step naming a mode this script does
# not have would keep exiting 0. scripts/check-gates.py asserts this for every
# gate here.
def _parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('--list', action='store_true', help='print every image reference examined, not only the failures')
    ap.add_argument('--offline', action='store_true',
                    help='enumerate and cross-check the references without asking a registry')
    return ap.parse_args()


if __name__ == "__main__":
    sys.exit(main(_parse_args()))
