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

The references:
  * the operator's own (repository + tag, falling back to appVersion the way
    the template does);
  * every image key in values.yaml below its top level, each read or
    reported: a block of repository and tag under an indented `image:` key,
    comments and blank lines inside it included; a flow mapping of them held
    on one line; or one `image:` value, a sequence item's first key included.
    A null, a templated value, an empty flow mapping and a block with no
    repository name no image. Any other image key stops the run, since this
    reads lines, not YAML, and so does a block's repository or tag that is not
    a value on the key's own line: a block scalar, an anchor, an alias, a tag
    or a flow collection;
  * every `image:` line in templates/ that a template action does not render;
  * the literal `image:` lines in the files/ trees the chart ships verbatim;
  * the image references compiled into the operator: any string naming
    ghcr.io, or another registry's host with a tag or digest.
A files/ literal that a template rewrites at render is a placeholder, not a
reference: the eval-runner literal in the Argo WorkflowTemplate renders as
values.yaml's evalRuntime.image, which is collected as an image block.

What this checks, in two halves:

  Offline (--offline). The references against each other, which is a fact
  about the commit:
    * each names its release by an explicit tag that is not `latest`;
    * the operator's tag in values.yaml is empty, so the template uses
      appVersion, or equal to appVersion;
    * each image repository is named at one tag;
    * no files/ literal holds a template's placeholder inside a longer value,
      which renders as neither the literal nor the values.yaml image.

  Registry (no flag). The offline checks, then every reference resolved in its
  registry. That answer is a fact about the world rather than the commit, so
  ci.yaml's image-refs job runs the offline half alone. The registry half runs
  from image-refs-registry.yaml on each push to main and weekly, from
  chart-drift.yaml weekly, and in ci.yaml's controls job, whose positive
  control runs it on the pull request's tree before planting an image no
  registry serves. Through that job, a pull request that names an unpublished
  image fails its merge gate.

A third-party reference is collected from the same places (in Go, a string
that names its registry's host) and resolved the same way, so a pin nobody
publishes any more fails like an unreleased one.

Usage:
    scripts/check-image-refs.py --offline    # the references against each other
    scripts/check-image-refs.py              # those, then each against its registry
    scripts/check-image-refs.py --list       # also print every reference examined
    scripts/check-image-refs.py --self-test  # the parsing and rules on fixed input
"""

from __future__ import annotations

import argparse

import re
import pathlib
import sys
from typing import NamedTuple

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _source_text import strip_comments
from _tooling import EXIT_CANNOT_EVALUATE, run_tool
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
# later is caught without editing a list. A ghcr.io reference needs no tag: a
# constant that names none is still a reference, one that names no release, and
# requiring the colon here would hide exactly that one from the check. Another
# registry's reference is a host with a dot, a path and a tag or digest: without
# the tag or digest, "eks.amazonaws.com/role-arn" and every other annotation key
# would read as an image.
# The string may be interpreted ("...") or raw (`...`).
GO_IMAGE_REF = re.compile(
    r'(?P<quote>["`])(?P<ref>ghcr\.io/[^"`\s]+'
    r"|(?:[a-z0-9-]+\.)+[a-z0-9-]+(?::[0-9]+)?/[a-z0-9._/-]+"
    r"(?::[A-Za-z0-9._-]+(?:@sha256:[a-f0-9]{64})?|@sha256:[a-f0-9]{64}))(?P=quote)"
)

# A template's .Files.Get pipeline, up to the action's closing braces. The
# replaces in it rewrite that file and no other.
FILES_GET = re.compile(r'\.Files\.Get\s+"([^"]+)"(.*?)\}\}', re.S)
REPLACE = re.compile(r'\breplace\s+"([^"]+)"')

# An `image:` line, as a mapping's key or a sequence item's first key, its
# value plain, single- or double-quoted.
IMAGE_LINE = re.compile(r"""^\s*(?:-\s+)?image:[ \t]*("[^"\s]+"|'[^'\s]+'|[^\s"'#]+)""")

# The start of a plain YAML value that is not a reference: a flow collection,
# an anchor, an alias, a tag or a block scalar's indicator.
NOT_A_REFERENCE = tuple("{[&*!|>")

# What a value opening with each of those indicators is. A key's value read off
# its line is the indicator and what follows it there, which for a block scalar
# is `>-` with the text on the lines below, so a reader that finds one says what
# it is rather than reading the indicator as the value.
INDICATOR_KINDS = {
    "|": "a block scalar", ">": "a block scalar", "&": "an anchor", "*": "an alias",
    "!": "a tag", "{": "a flow collection", "[": "a flow collection",
}

# YAML's null, as a value naming no image.
NULLS = ("null", "Null", "NULL", "~")

# An `image:` line's whole value, whatever it holds.
IMAGE_VALUE = re.compile(r"^\s*(?:-\s+)?image:[ \t]*(?P<value>\S.*?)[ \t]*$")

# A values.yaml image block, read with comments blanked: an indented `image:`
# header with nothing after it, and the lines under it, indented deeper or blank.
IMAGE_BLOCK = re.compile(r"^([ \t]+)image:[ \t]*\n((?:(?:\1[ \t]+\S.*|[ \t]*)\n)+)", re.M)

# Any image key: a block mapping's, a sequence item's first, or one in a flow
# mapping; plain or quoted. values_images reads each one below the top level or
# reports it.
IMAGE_KEY = re.compile(r"""(?:^[ \t]*(?:-[ \t]+)?|[{,][ \t]*)(?:image|"image"|'image')[ \t]*:(?=\s|$|["'{\[])""", re.M)

# An `image:` line whose value is a flow mapping held on the line, and one that
# opens a flow mapping and does not close it there.
FLOW_IMAGE = re.compile(r"^\s*(?:-\s+)?image:[ \t]*\{(?P<body>[^{}]*)\}[ \t]*(?:#.*)?$")
OPEN_FLOW_IMAGE = re.compile(r"^\s*(?:-\s+)?image:[ \t]*\{[^}]*$")

# How long one registry lookup may take. A lookup that does not finish decided
# nothing about the reference, so the run stops as unable to evaluate.
REGISTRY_TIMEOUT_SECONDS = 120

# References that genuinely do not resolve, each with the reason and what
# closing it means. A ledger of known gaps, not a mute button: every entry is
# printed loudly on each run, and an entry whose image HAS been published fails
# the check, so it cannot outlive the gap it records.
#
# Keep it empty when you can. An unargued entry turns this gate into a list of
# things it has agreed not to look at.
UNPUBLISHED_BY_DESIGN: dict[str, str] = {}


def unquote(value: str) -> str:
    """A YAML scalar without the quotes that delimit it."""
    value = value.strip()
    if len(value) >= 2 and value[0] == value[-1] and value[0] in "'\"":
        return value[1:-1]
    return value


class UnreadValue(ValueError):
    """A key whose value is not one written on the key's own line. `offset` is
    where the value starts, in the text the reader searched."""

    def __init__(self, message: str, offset: int):
        super().__init__(message)
        self.offset = offset


def read_value(raw: str, key: str, offset: int) -> str:
    """A value as read off its key's line, unquoted. One that opens a block
    scalar, an anchor, an alias, a tag or a flow collection raises UnreadValue
    naming it: quoted, the same characters are a value; unquoted, they are YAML
    this reads no value from."""
    raw = raw.strip()
    kind = INDICATOR_KINDS.get(raw[:1])
    if kind:
        raise UnreadValue(
            f"{key} is {kind} ({raw}), not a value written on the key's own line, which is all this "
            f"reads; write the {key} there, plain or quoted",
            offset,
        )
    return unquote(raw)


def scalar(text: str, key: str) -> str | None:
    """Top-level-ish scalar lookup. Deliberately not a YAML parse.

    values.yaml and Chart.yaml here are hand-written with comments that carry
    meaning; a round-trip through a loader would work but pulling two strings
    out is not worth the dependency, and the patterns are anchored enough that
    a near-miss fails loudly rather than silently matching the wrong key.
    """
    m = re.search(
        rf"""^[ \t]*{re.escape(key)}:[ \t]*("[^"\n]*"|'[^'\n]*'|[^#\n]*?)[ \t]*(?:#.*)?$""",
        text,
        re.M,
    )
    return read_value(m.group(1), key, m.start(1)) if m else None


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

    try:
        app_version = scalar(chart_yaml, "appVersion")
    except UnreadValue as exc:
        print(f"charts/operator/Chart.yaml line {line_of(chart_yaml, exc.offset)}: {exc}", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    if not app_version:
        print("could not read appVersion from charts/operator/Chart.yaml", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)

    block = re.search(r"^image:[ \t]*(?:#[^\n]*)?\n((?:\s+.*\n)+)", values_yaml, re.M)
    if not block:
        print("could not find the top-level image: block in values.yaml", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    try:
        repo = scalar(block.group(1), "repository")
        tag = scalar(block.group(1), "tag") or ""
    except UnreadValue as exc:
        line = line_of(values_yaml, block.start(1) + exc.offset)
        print(f"charts/operator/values.yaml line {line}: the operator image's {exc}", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    if not repo:
        print("could not read the operator image repository from values.yaml", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    return OperatorImage(
        repository=repo,
        tag=tag,
        app_version=app_version,
        where=f"charts/operator/values.yaml:{line_of(values_yaml, block.start())}",
    )


def pipeline_replaces(template: str) -> dict[str, set[str]]:
    """files/ path -> the strings this template's pipeline for it replaces."""
    out: dict[str, set[str]] = {}
    for got, pipeline in FILES_GET.findall(template):
        out.setdefault(got, set()).update(REPLACE.findall(pipeline))
    return out


def rewritten_literals() -> dict[str, set[str]]:
    """files/ path, relative to the chart -> the strings a template replaces in it."""
    out: dict[str, set[str]] = {}
    for tpl in sorted((CHART / "templates").rglob("*")):
        if tpl.is_file():
            for got, replaced in pipeline_replaces(tpl.read_text()).items():
                out.setdefault(got, set()).update(replaced)
    return out


def literal_images(text: str) -> list[tuple[int, str]]:
    """(line, value) for each `image:` line in text that holds its value on the
    line, unquoted. A value a template action renders is not a reference until
    it renders, so a line holding `{{` is left to whatever it renders from. A
    null, a flow collection, an anchor, an alias, a tag or a block scalar names
    no image on the line, and is left alone too."""
    out: list[tuple[int, str]] = []
    for i, line in enumerate(text.splitlines(), 1):
        m = IMAGE_LINE.match(line)
        if not m:
            continue
        literal = unquote(m.group(1))
        if "{{" in literal or literal in NULLS or literal.startswith(NOT_A_REFERENCE):
            continue
        out.append((i, literal))
    return out


def flow_mapping(body: str) -> dict[str, str]:
    """The keys and values of a flow mapping's body, unquoted."""
    out: dict[str, str] = {}
    for pair in body.split(","):
        key, sep, value = pair.partition(":")
        if sep:
            out[unquote(key)] = unquote(value)
    return out


def block_scalar(body: str, key: str) -> str | None:
    """A key's scalar at a block's own level, the indentation of its first line
    that holds anything. A key nested deeper belongs to another mapping."""
    first = next((line for line in body.splitlines() if line.strip()), "")
    indent = first[: len(first) - len(first.lstrip())]
    m = re.search(rf"""^{re.escape(indent)}{re.escape(key)}:[ \t]*("[^"\n]*"|'[^'\n]*'|[^\n]*?)[ \t]*$""", body, re.M)
    return read_value(m.group(1), key, m.start(1)) if m else None


def values_images(values_yaml: str) -> tuple[list[tuple[int, str]], list[str]]:
    """(line, ref) for each image a values file names below its top level, and
    the lines this cannot read.

    Every image key below the top level is read or reported, so the run never
    passes an image it did not see. Read with comments blanked, three shapes
    are read: a block of repository and tag under an indented `image:` key,
    blank lines and comments inside it included; a flow mapping of them held on
    one line; and one `image:` value, a sequence item's first key included. A
    block with a repository and no tag still renders a reference, one that
    names no release, so it is collected rather than passed over. A null, a
    templated value, an empty flow mapping and a block with no repository name
    no image, and are left alone. Any other image key is reported: a block
    under a sequence item's key, a quoted key, an anchor, alias, tag or block
    scalar, and a flow mapping that nests or spans lines. So is a block whose
    repository or tag is not a value on the key's own line, such as a block
    scalar: read off the line, it is its indicator, `>-`, which is no image.
    """
    code = strip_comments(values_yaml, "yaml")
    refs: list[tuple[int, str]] = []
    read: set[int] = set()
    unread: list[str] = []
    for m in IMAGE_BLOCK.finditer(code):
        line = line_of(code, m.end(1))
        read.add(line)
        try:
            repo = block_scalar(m.group(2), "repository")
            tag = block_scalar(m.group(2), "tag") if repo else None
        except UnreadValue as exc:
            unread.append(f"line {line_of(code, m.start(2) + exc.offset)}: an image block's {exc}")
            continue
        if repo:
            refs.append((line, f"{repo}:{tag}" if tag else repo))
    spanning: set[int] = set()
    for i, line in enumerate(code.splitlines(), 1):
        flow = FLOW_IMAGE.match(line)
        value = IMAGE_VALUE.match(line)
        if flow:
            read.add(i)
            fields = flow_mapping(flow.group("body"))
            if fields.get("repository"):
                tag = fields.get("tag", "")
                refs.append((i, f"{fields['repository']}:{tag}" if tag else fields["repository"]))
        elif OPEN_FLOW_IMAGE.match(line):
            spanning.add(i)
        elif value and (unquote(value.group("value")) in NULLS or "{{" in value.group("value")):
            read.add(i)
    # An image written as one value rather than a block: `image: <ref>`, at any
    # depth. A block's own `image:` line holds no value, so it is not read twice.
    for i, literal in literal_images(code):
        read.add(i)
        refs.append((i, literal))
    for m in IMAGE_KEY.finditer(code):
        i = line_of(code, m.start())
        if m.group(0).startswith("image") or i in read:
            continue  # the top level's own image, which operator_image() reads, or one read above
        if i in spanning:
            unread.append(f"line {i}: an image: flow mapping that spans lines; hold it on one line, or write a block")
        else:
            unread.append(
                f"line {i}: an image key this cannot read; write it as a block of repository and tag "
                "under an indented image: key, a flow mapping of them on one line, or one value"
            )
    return sorted(refs), sorted(unread, key=lambda problem: int(problem.split(":")[0].split()[1]))


def files_literals() -> list[tuple[str, str, set[str]]]:
    """(where, literal, the strings the chart replaces in that file) for each
    `image:` line in the files/ trees the chart ships verbatim."""
    rewritten = rewritten_literals()
    out: list[tuple[str, str, set[str]]] = []
    for path in sorted((CHART / "files").rglob("*.yaml")):
        replaced = rewritten.get(path.relative_to(CHART).as_posix(), set())
        for i, literal in literal_images(path.read_text()):
            out.append((f"{path.relative_to(ROOT)}:{i}", literal, replaced))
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

    # Every other image key values.yaml holds, each one read or reported: the
    # blocks below the top level, the flow mappings and the plain values.
    nested, unread = values_images(values_yaml)
    if unread:
        for problem in unread:
            print(f"charts/operator/values.yaml {problem}", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    for i, ref in nested:
        refs.append((f"charts/operator/values.yaml:{i}", ref))

    # An image written straight into a template. The operator's own
    # `image: {{ include "operator.image" . }}` renders from values.yaml and is
    # collected above; a literal renders as written wherever its template does.
    for tpl in sorted((CHART / "templates").rglob("*")):
        if tpl.is_file():
            for i, literal in literal_images(tpl.read_text()):
                refs.append((f"{tpl.relative_to(ROOT)}:{i}", literal))

    # Literal image: lines in the files/ trees (the Argo WorkflowTemplate).
    # Helm's replace matches anywhere in the text, so a literal holding a
    # template's placeholder renders rewritten: whole, it is the values.yaml
    # image collected above (templates/eval-runtime/workflowtemplate.yaml turns
    # the eval-runner literal into evalRuntime.image); inside a longer value, it
    # is a reference no file states, which disagreements() reports. Counted as
    # written, a placeholder would send the registry after an image no cluster
    # runs. Every other literal renders as written and is collected.
    for where, literal, replaced in files_literals():
        if not any(placeholder in literal for placeholder in replaced):
            refs.append((where, literal))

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
                refs.append((f"{path.relative_to(ROOT)}:{i}", m.group("ref")))
    if go_refs == 0:
        # The operator has always compiled in at least one image reference. Zero
        # means the pattern stopped matching, not that the class went away — and
        # a silently-empty source is how this check would go back to being blind
        # to exactly what it was widened for.
        print("could not find any image reference in operators/**.go — the",
              file=sys.stderr)
        print("Go source scan matched nothing, so it is asserting nothing.", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)

    return refs


def release_findings(named_at: dict[str, list[str]]) -> list[tuple[str, list[str], str]]:
    """(finding, places, what to do) for each reference that names no release,
    and each repository named at more than one tag."""
    found: list[tuple[str, list[str], str]] = []

    for ref, places in named_at.items():
        _, tag, digest = split_ref(ref)
        if tag == "latest":
            why = "latest is whatever was pushed last, not a release; pin the release's tag"
        elif not tag and digest:
            why = "a digest pins the content but names no release; put the release's tag before it"
        elif not tag:
            why = "with no tag it pulls latest, whatever was pushed last; pin the release's tag"
        else:
            continue
        found.append((f"{ref} names no release", places, why))

    tags: dict[str, dict[str, list[str]]] = {}
    for ref in named_at:
        repo, tag, _ = split_ref(ref)
        if tag:  # a reference with no tag is reported above
            tags.setdefault(repo, {}).setdefault(tag, []).append(ref)
    for repo, by_tag in tags.items():
        if len(by_tag) > 1:
            found.append((
                f"{repo} is named at {len(by_tag)} tags",
                [f"{ref}  {where}" for refs in by_tag.values() for ref in refs for where in named_at[ref]],
                "a release moved one pin and missed the rest. A files/ literal among them holds no "
                "template placeholder, so its step runs it as written",
            ))
    return found


def disagreements(named_at: dict[str, list[str]]) -> list[tuple[str, list[str], str]]:
    """(finding, places, what to do) for each reference the tree contradicts."""
    found = release_findings(named_at)

    op = operator_image()
    if op.tag and op.tag != op.app_version:
        found.append((
            f"{op.repository}:{op.tag} is not appVersion {op.app_version}",
            [op.where],
            "the chart would run an operator other than the release Chart.yaml names; "
            'leave the tag "" so the template uses appVersion',
        ))

    for where, literal, replaced in files_literals():
        for placeholder in sorted(replaced):
            if placeholder in literal and literal != placeholder:
                found.append((
                    f"{literal} holds the placeholder {placeholder}",
                    [where],
                    "the template rewrites the placeholder inside it, so the step runs neither "
                    "this literal nor values.yaml's image; write the placeholder alone, or a "
                    "reference that does not contain it",
                ))
    return found


def resolves(ref: str) -> tuple[bool, str]:
    """Ask a registry whether the reference is servable.

    `docker manifest inspect` is the check that matches what a kubelet does —
    it resolves the tag to a manifest. It needs no local pull and works
    unauthenticated against public GHCR and Docker Hub; in CI the workflow's
    GITHUB_TOKEN covers private packages via a prior docker login.
    """
    r = run_tool(["docker", "manifest", "inspect", ref], timeout=REGISTRY_TIMEOUT_SECONDS)
    if r.returncode == 0:
        return True, ""
    out = (r.stdout + r.stderr).strip()
    return False, out.splitlines()[0] if out else "no output"


def self_test() -> int:
    """The parsing and the release rules against fixed input, so a change that
    loosens either fails here rather than on a tree that happens to carry the
    shape it stopped reading."""
    failures: list[str] = []

    def expect(what: str, got: object, want: object) -> None:
        if got != want:
            failures.append(f"{what}: got {got!r}, want {want!r}")

    for ref, want in [
        ("ghcr.io/o/r:1.0", ("ghcr.io/o/r", "1.0", "")),
        ("localhost:5000/r", ("localhost:5000/r", "", "")),
        ("localhost:5000/r:1.0", ("localhost:5000/r", "1.0", "")),
        ("ghcr.io/o/r@sha256:ab", ("ghcr.io/o/r", "", "sha256:ab")),
        ("ghcr.io/o/r:1.0@sha256:ab", ("ghcr.io/o/r", "1.0", "sha256:ab")),
    ]:
        expect(f"split_ref({ref!r})", split_ref(ref), want)

    for line, want in [
        ('tag: "0.1.2"', "0.1.2"),
        ("tag: '0.1.2'", "0.1.2"),
        ("tag: 0.1.2", "0.1.2"),
        ("tag: 'latest'  # pinned", "latest"),
        ('tag: "" # defaults to .Chart.AppVersion if empty', ""),
    ]:
        expect(f"scalar({line!r})", scalar(line + "\n", "tag"), want)

    def unread(read) -> str | None:
        """The message a reader raises for a value it does not read, or None."""
        try:
            read()
        except UnreadValue as exc:
            return str(exc).split(",")[0]
        return None

    for text, want in [
        ("tag: >-\n  1.0\n", "tag is a block scalar (>-)"),
        ("tag: |\n  1.0\n", "tag is a block scalar (|)"),
        ("tag: &t 1.0\n", "tag is an anchor (&t 1.0)"),
        ("tag: *t\n", "tag is an alias (*t)"),
        ("tag: !!str 1.0\n", "tag is a tag (!!str 1.0)"),
        ('tag: ">-"\n', None),
    ]:
        expect(f"scalar({text!r}) refused", unread(lambda: scalar(text, "tag")), want)

    for line, want in [
        ("        image: ghcr.io/o/r:1.0", "ghcr.io/o/r:1.0"),
        ("        image: 'ghcr.io/o/r:latest'", "ghcr.io/o/r:latest"),
        ('        image: "ghcr.io/o/r:1.0"  # pinned', "ghcr.io/o/r:1.0"),
    ]:
        m = IMAGE_LINE.match(line)
        expect(f"image line {line.strip()!r}", unquote(m.group(1)) if m else None, want)

    expect(
        "image lines read as a key and as a sequence item's first key; block headers, comments, "
        "rendered values and values that name no image left alone",
        literal_images(
            "image:\n"
            "  repository: ghcr.io/o/op\n"
            "sidecar:\n"
            "  image: public.ecr.aws/o/side:2.0\n"
            "# image: ghcr.io/o/commented:1.0\n"
            "          image: {{ include \"operator.image\" . }}\n"
            '          image: "{{ .Values.x.image }}"\n'
            "          image: busybox:1.36\n"
            "        - image: quay.io/o/item:3.1\n"
            "          name: item\n"
            "  image: {}\n"
            "  image: null\n"
            "  image: ~\n"
            "  image: &img ghcr.io/o/anchored:1.0\n"
            "  image: *img\n"
        ),
        [(4, "public.ecr.aws/o/side:2.0"), (8, "busybox:1.36"), (9, "quay.io/o/item:3.1")],
    )

    expect(
        "values.yaml images: blocks with a bare or a commented header, flow mappings held on a "
        "line, and plain values; the top level, empty flow mappings and blocks with no repository "
        "left alone",
        values_images(
            "image:\n"
            "  repository: ghcr.io/o/op\n"
            "\n"
            "evalRuntime:\n"
            "  image:\n"
            "    repository: ghcr.io/o/eval\n"
            "    tag: \"0.1.3\"\n"
            "  sidecar:\n"
            "    image:  # the log shipper\n"
            "      repository: docker.io/o/ship\n"
            "  helper:\n"
            "    image: {repository: ghcr.io/o/help, tag: '2.0'}  # pinned\n"
            "  extras:\n"
            "    - image: {repository: \"quay.io/o/item\"}\n"
            "  none:\n"
            "    image: {}\n"
            "  bare:\n"
            "    image:\n"
            "      pullPolicy: Always\n"
            "  plain:\n"
            "    image: public.ecr.aws/o/plain:3.1\n"
        ),
        ([(5, "ghcr.io/o/eval:0.1.3"), (9, "docker.io/o/ship"), (12, "ghcr.io/o/help:2.0"),
          (14, "quay.io/o/item"), (21, "public.ecr.aws/o/plain:3.1")], []),
    )
    expect(
        "a block whose repository or tag is not a value on its line is reported at that line, "
        "naming what it is, and not read as the indicator: a block scalar, with a tag and without, "
        "and an alias",
        values_images(
            "evalRuntime:\n"
            "  image:\n"
            "    repository: >-\n"
            "      ghcr.io/o/eval\n"
            "    tag: \"0.1.3\"\n"
            "  sidecar:\n"
            "    image:\n"
            "      repository: |\n"
            "        docker.io/o/ship\n"
            "  helper:\n"
            "    image:\n"
            "      repository: ghcr.io/o/help\n"
            "      tag: *pinned\n"
            "  quoted:\n"
            "    image:\n"
            "      repository: \">-not-an-indicator\"\n"
        ),
        ([(15, ">-not-an-indicator")], [
            "line 3: an image block's repository is a block scalar (>-), not a value written on the key's "
            "own line, which is all this reads; write the repository there, plain or quoted",
            "line 8: an image block's repository is a block scalar (|), not a value written on the key's "
            "own line, which is all this reads; write the repository there, plain or quoted",
            "line 13: an image block's tag is an alias (*pinned), not a value written on the key's own "
            "line, which is all this reads; write the tag there, plain or quoted",
        ]),
    )
    expect(
        "a flow mapping that spans lines is reported, not passed over",
        values_images("helper:\n  image: {repository: ghcr.io/o/help,\n    tag: '2.0'}\n")[1],
        ["line 2: an image: flow mapping that spans lines; hold it on one line, or write a block"],
    )
    expect(
        "a values.yaml block read through a column-0 comment and a blank line, its keys at its own "
        "level only, and a templated value left alone",
        values_images(
            "evalRuntime:\n"
            "  image:\n"
            "# the runner\n"
            "    repository: ghcr.io/o/eval\n"
            "\n"
            "    tag: \"0.1.3\"\n"
            "  deep:\n"
            "    image:\n"
            "      repository: ghcr.io/o/deep\n"
            "      extra:\n"
            "        tag: not-this-one\n"
            "  templated:\n"
            "    image: \"{{ .Values.global.image }}\"\n"
        ),
        ([(2, "ghcr.io/o/eval:0.1.3"), (8, "ghcr.io/o/deep")], []),
    )
    expect(
        "every other image key below the top level reported, not passed over: a block under a "
        "sequence item, a nested flow mapping, a quoted key, an anchor, an alias, a key inside "
        "another key's flow mapping",
        [problem.split(":")[0] for problem in values_images(
            "sidecars:\n"
            "  - image:\n"
            "      repository: quay.io/o/seq\n"
            "      tag: '1.0'\n"
            "helper:\n"
            "  image: {repository: quay.io/o/nest, extra: {a: b}}\n"
            "quoted:\n"
            "  \"image\": {repository: quay.io/o/quoted, tag: '1.0'}\n"
            "anchored:\n"
            "  image: &img\n"
            "    repository: quay.io/o/anchored\n"
            "aliased:\n"
            "  image: *img\n"
            "inline:\n"
            "  spec: {image: quay.io/o/inline:1.0}\n"
        )[1]],
        ["line 2", "line 6", "line 8", "line 10", "line 13", "line 15"],
    )

    for literal, want in [
        ('"ghcr.io/o/r"', "ghcr.io/o/r"),
        ('"ghcr.io/o/r:1.0"', "ghcr.io/o/r:1.0"),
        ('"docker.io/library/busybox:1.36"', "docker.io/library/busybox:1.36"),
        ('"public.ecr.aws/o/r@sha256:' + "a" * 64 + '"', "public.ecr.aws/o/r@sha256:" + "a" * 64),
        ('"registry.example.com:5000/o/r:1.0"', "registry.example.com:5000/o/r:1.0"),
        ("`docker.io/library/busybox:1.36`", "docker.io/library/busybox:1.36"),
        ('"eks.amazonaws.com/role-arn"', None),
        ('"app.kubernetes.io/name"', None),
        ('"https://example.com/o/r:1.0"', None),
        ('"docker.io/o/r:1.0`', None),
    ]:
        m = GO_IMAGE_REF.search(f"x := {literal}")
        expect(f"Go reference {literal}", m.group("ref") if m else None, want)

    expect(
        "a replace belongs to its own Files.Get pipeline",
        pipeline_replaces('{{ .Files.Get "files/a.yaml" | replace "X" "Y" }}\n{{ .Files.Get "files/b.yaml" }}'),
        {"files/a.yaml": {"X"}, "files/b.yaml": set()},
    )

    headlines = {f for f, _, _ in release_findings({
        "r/latest:latest": ["a"],
        "r/untagged": ["b"],
        "r/digest@sha256:ab": ["c"],
        "r/pinned:1.0": ["d"],
        "r/pinned:1.0@sha256:ab": ["e"],
        "r/moved:1.0": ["f"],
        "r/moved:2.0": ["g"],
    })}
    expect("release findings", headlines, {
        "r/latest:latest names no release",
        "r/untagged names no release",
        "r/digest@sha256:ab names no release",
        "r/moved is named at 2 tags",
    })

    if failures:
        print(f"{len(failures)} self-test failure(s):", file=sys.stderr)
        for f in failures:
            print(f"  - {f}", file=sys.stderr)
        return 1
    print("✓ check-image-refs self-test: references split, YAML scalars and image lines read in "
          "every quoting and as sequence items, values.yaml blocks read through comments and blank "
          "lines at their own level and flow mappings on one line, a block scalar, anchor, alias or "
          "tag where a value belongs reported rather than read as its indicator, every other image "
          "key below the top level reported, rendered and non-reference values left alone, Go "
          "references in either string form told from "
          "annotation keys, replaces scoped to their pipeline, and each release rule decided on "
          "fixed input")
    return 0


def main(args: argparse.Namespace) -> int:
    if args.self_test:
        return self_test()

    show = args.list
    refs = chart_images()
    if not refs:
        print("no image references found — the collector is broken, not the chart", file=sys.stderr)
        return EXIT_CANNOT_EVALUATE

    # A reference named in several places is one question for the registry.
    named_at: dict[str, list[str]] = {}
    for where, ref in refs:
        named_at.setdefault(ref, []).append(where)

    found = disagreements(named_at)
    # The registry loop below prints each reference it asks about. A run that
    # never reaches it prints them here instead.
    if show and (args.offline or found):
        for ref, places in named_at.items():
            print(f"      {ref}")
            for where in places:
                print(f"        {where}")
        print()

    if found:
        print("these image references contradict the tree:")
        for finding, places, fix in found:
            print(f"  {finding}")
            for where in places:
                print(f"    {where}")
            print(f"    {fix}")
        return 1

    if args.offline:
        # The commit-controlled half ends here; the registry is the part that
        # is not about this commit.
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
    ap.add_argument('--self-test', action='store_true',
                    help='check the reference parsing and the release rules against fixed input')
    return ap.parse_args()


if __name__ == "__main__":
    sys.exit(main(_parse_args()))
