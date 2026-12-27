#!/usr/bin/env python3
"""Positive controls: every gate is proven to reject by introducing its violation.

A gate that has only been READ is a gate being trusted. Reading finds the
defects you already have words for, and the ones that matter are the ones you do
not — this repo shipped a parity gate that matched over raw source, so a
commented-out declaration above the live one won the search and the gate
reported the comment's members. It read correctly. It was blind.

So each gate here carries a control that makes the exact edit the gate exists to
catch, runs the gate, and requires a non-zero exit. Three properties make that
mean something:

  ANTI-VACUITY. A gate with no control fails this run, and a control naming a
  gate that no longer exists fails it too. The suite cannot quietly shrink to
  the gates someone remembered — which is the same silent-absence failure the
  gates themselves are written against.

  AN ANCHOR IS NOT A VALUE. A control that names its edit by quoting a version,
  a pinned tool release or a default model id stops matching the moment ordinary
  work moves that value, and a control that matches nothing mutates nothing.
  Controls over such text derive their anchor from the file's shape instead —
  see Control — and the run fails when the shape moves, which is the change that
  should be read.

  CLEAN BEFORE MUTATING. Every control asserts the gate passes on the unmodified
  tree first. Without that a non-zero exit proves nothing: the gate might have
  been failing all along for an unrelated reason, and the control would report a
  pass while measuring something else entirely.

  RESTORE ALWAYS. Mutations are applied to real files and reverted in a finally
  block, with the original bytes held in memory. A control that leaves the tree
  dirty turns the next gate's clean-check into a false negative.

WHAT THIS DOES NOT COVER

Stated rather than rounded up, because a limit left unstated is a limit that
reads as coverage:

  * The harness cannot control ITSELF, and check-gates.py is exempt because its
    own probe is already a mutation. So two of the gates in scripts/ are held to
    the anti-vacuity floor by nothing but this paragraph. Both fail open.
  * Fixtures are MUTATED COPIES of real files, not built from literals. Building
    them from literals would delete the did-the-edit-land question outright
    rather than defending against it, and the defence is what is implemented
    here. Several gates discover their inputs by walking the repository, so a
    literal fixture for those would have to be a repository — a real cost, not a
    design preference.
  * A control proves a gate rejects ONE violation. A gate can still be blind to
    a second shape nobody thought to plant, which is how the RouteAPI gate
    shipped: it rejected the drift it was written for and read a comment as code.

    scripts/check-controls.py [--list]
"""

from __future__ import annotations

import argparse
import json
import pathlib
import re
import subprocess
import sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import require_binary

ROOT = pathlib.Path(__file__).resolve().parent.parent
SCRIPTS = ROOT / "scripts"

# Gates that take a mutation-based control. A gate absent from here fails the
# anti-vacuity check below; add a control rather than an exemption.
#
# Two gates are exempt for a stated reason rather than by omission:
#   check-gates.py       — its own probe is a mutation (it writes a deliberately
#                          permissive gate and requires it to be caught), so a
#                          control here would test the same thing twice.
#   check-controls.py    — this file.
EXEMPT = {
    "check-gates.py": "carries its own mutation probe: writes a permissive gate and requires it to be caught",
    "check-controls.py": "is the control harness",
}


class ControlAnchorError(Exception):
    """The control could not decide what to edit in this file."""


# Text that carries a VALUE rather than a shape: a dotted version, a v-prefixed
# release, an image digest, a model id's version suffix. A literal anchor
# quoting one of these has an expiry date it does not state — the next Renovate
# bump, chart release or model refresh removes it, the control stops matching,
# and a control that matches nothing mutates nothing while still being counted
# as declared.
#
# Enforced at construction rather than described, because the description is
# what was already there: the chart-version control quoted a version, the
# paragraph above the class said to anchor on shape, and the control expired
# anyway. There is no opt-out. A control that needs to sit on such a line
# derives its anchor instead, which is strictly more capable — a pattern can
# always name the literal it replaces.
VALUE_SHAPED = re.compile(r"\d+\.\d+(\.\d+)?|\bv\d+\.\d+|sha256:[0-9a-f]{8,}|-v\d+(:\d+)?\b")


class Control:
    """One (file, edit) pair that must make a gate fail.

    The edit is named in one of two forms, and which one is correct is a
    property of what the anchor text IS.

      LITERAL (before / after) — right when the anchor is a declaration whose
      wording is itself the thing under test: a type union, a permissions block,
      a resource name. Changing it is the deliberate act the gate exists to
      catch, so a control that stops matching is telling the truth.

      DERIVED (anchor / rewrite) — required when the anchor carries a VALUE that
      ordinary work moves: a chart version, a pinned tool release, a default
      model id. A literal there is a control with an expiry date. It does not
      fail loudly at the moment it expires — it fails on whatever unrelated
      commit next moves the value, in a run whose author has no reason to think
      about this file, and the message is about an anchor rather than about the
      gate. `anchor` is a regex that must match EXACTLY ONCE, and `rewrite`
      turns that match into the replacement, so the edit is described by the
      file's shape and the value it holds is the file's business.

    A derived control also has to keep the property that makes the mutation
    evidence: the replacement must make the gate reject whatever the file
    currently says. Choosing a value that is invalid by construction — a version
    below every version, an id no vocabulary contains — is what buys that,
    rather than a value chosen by looking at the file once.
    """

    def __init__(
        self,
        gate: str,
        path: str,
        catches: str,
        expect_output: str,
        before: str | None = None,
        after: str | None = None,
        anchor: str | None = None,
        rewrite=None,
        args: list[str] | None = None,
        expect_reject: bool = True,
        # Seconds this gate is given. The default suits a gate that reads the
        # tree; a gate that RUNS other gates needs its own budget.
        timeout: int = 300,
    ):
        self.gate = gate
        self.path = ROOT / path
        literal = before is not None and after is not None
        derived = anchor is not None and rewrite is not None
        if literal == derived:
            raise ValueError(
                f"control for {gate} must name its edit exactly one way: before+after (literal) "
                "or anchor+rewrite (derived from the file's shape)"
            )
        if literal:
            carried = VALUE_SHAPED.search(before)
            if carried:
                raise ValueError(
                    f"control for {gate} anchors on the literal {before[:60]!r}, which carries the "
                    f"value {carried.group(0)!r}. A value moves on ordinary work and takes the "
                    "anchor with it. Give this control anchor= (a regex naming the line's shape) "
                    "and rewrite= instead."
                )
        self.before = before
        self.after = after
        self.anchor = re.compile(anchor) if anchor else None
        self.rewrite = rewrite
        self.catches = catches
        self.args = args or []
        # REQUIRED. The gate must not only reject — its rejection must NAME the
        # violation this control planted.
        #
        # Exit status alone cannot separate "the gate failed" from "the gate
        # found what I planted". A gate rejecting the mutated fixture for an
        # unrelated reason — a missing dependency, a pre-existing finding
        # elsewhere in the file — scores as proof it catches this violation, and
        # the control then guards nothing while reporting that it does.
        if not expect_output:
            raise ValueError(f"control for {gate} declares no expect_output; a rejection that does not name the planted violation is not evidence about it")
        self.expect_output = expect_output
        # Most controls plant a violation and require a rejection. A few plant
        # something that must NOT trip the gate — the near-miss that proves the
        # gate is not over-matching. Without this the floor is one-sided at the
        # control level: it can show a gate rejects, never that it discriminates,
        # and a gate rejecting everything would pass every control it has.
        self.expect_reject = expect_reject
        self.timeout = timeout

    def resolve(self, text: str) -> tuple[str, str]:
        """The (before, after) pair for THIS text.

        Raises rather than returning a sentinel: a control that cannot find what
        it edits has to stop the run, and a caller that forgets to check a
        sentinel would record the control as proven.
        """
        if self.anchor is None:
            if self.before not in text:
                raise ControlAnchorError(
                    "the control's anchor text is gone, so it mutates nothing and proves nothing. "
                    "Re-point the control at the current shape of the file — and if the text that "
                    "vanished was a value ordinary work moves, give the control an anchor pattern "
                    "instead of a literal."
                )
            return self.before, self.after
        hits = list(self.anchor.finditer(text))
        if not hits:
            raise ControlAnchorError(
                f"the control's anchor pattern {self.anchor.pattern!r} matches nothing in the file, "
                "so it mutates nothing and proves nothing. The file's SHAPE moved, which is the one "
                "thing a derived anchor is not allowed to survive silently."
            )
        if len(hits) > 1:
            raise ControlAnchorError(
                f"the control's anchor pattern {self.anchor.pattern!r} matches {len(hits)} places, so "
                "which one it mutates is decided by the file rather than by the control. Narrow the "
                "pattern until it names one."
            )
        match = hits[0]
        return match.group(0), self.rewrite(match)


# Exit codes that are NOT a verdict about the tree. Every one of them exits
# non-zero, which is indistinguishable from a rejection unless it is named.
NOT_A_REJECTION = {
    2: "argparse usage error — the gate never reached its check",
    3: "precondition failure — a tool the gate needs is missing or does not run",
    126: "found but not executable",
    124: "timed out — the gate never finished, so it rejected nothing",
    127: "command not found",
}

def crash_reason(returncode: int) -> str | None:
    """Why this exit is not a verdict about the tree, or None if it is a rejection.

    Kept separate from the verdict loop so the self-test can attack it directly.
    A rule that only exists inline is a rule nothing has ever exercised.
    """
    if returncode > 128:
        return "killed by a signal"
    return NOT_A_REJECTION.get(returncode)


# Where buildVClusterValues states what the vcluster chart deploys. The chart also
# writes whatever manifest it is given to deploy on the host, so an edit here can
# plant any object in its render.
VCLUSTER_DEPLOYS = '\t\t\t"deploy": map[string]interface{}{\n'


def vcluster_deploys_on_host(manifest: str) -> str:
    """VCLUSTER_DEPLOYS with manifest deployed on the host as well."""
    return f'{VCLUSTER_DEPLOYS}\t\t\t\t"host": map[string]interface{{}}{{"manifests": {json.dumps(manifest)}}},\n'


CONTROLS = [
    Control(
        gate="check-route-api-parity.py",
        path="packages/eval-runner/src/model.ts",
        before="export type RouteAPI = 'Anthropic' | 'OpenAI';",
        after="export type RouteAPI = 'Anthropic';",
        catches="a member dropped from the TypeScript union while the CRD still admits it — "
        "the runner then posts the wrong body at a gateway reporting healthy",
        expect_output='Anthropic',
    ),
    Control(
        gate="check-route-api-parity.py",
        path="packages/eval-runner/src/model.ts",
        before="export type RouteAPI = 'Anthropic' | 'OpenAI';",
        after="// export type RouteAPI = 'Anthropic' | 'OpenAI';\nexport type RouteAPI = 'Anthropic';",
        catches="the SAME drift hidden behind a comment. This is the control that found the gate "
        "blind: matching over raw text, the commented-out line won the search and the gate "
        "reported the comment's members instead of the code's",
        expect_output='Anthropic',
    ),
    Control(
        gate="check-version-pins.py",
        path=".github/workflows/security.yaml",
        # Derived: the anchor is a version Renovate exists to move, so a literal
        # here expires on a bot's schedule rather than a person's. The pattern
        # names the pin's SHAPE and carries its indentation into the line the
        # mutation adds, so the fixture stays valid YAML wherever the block sits.
        anchor=r'(?m)^([ \t]*)GITLEAKS_VERSION: "[^"]+"$',
        rewrite=lambda m: f'{m.group(0)}\n{m.group(1)}UNWATCHED_TOOL_VERSION: "1.0.0"',
        catches="a new pinned tool version with no Renovate customManager watching it",
        expect_output='UNWATCHED_TOOL_VERSION',
    ),
    Control(
        gate="check-version-pins.py",
        path=".github/workflows/release.yaml",
        # Derived for the reason the control above states. Three jobs carry the
        # same installer input, so the anchor is the first one under the
        # operator-image job key: a job id is workflow structure, so the anchor
        # matches exactly once and moves only when the job does.
        anchor=r'(?ms)^  operator-image:\n.*?^([ \t]*)cosign-release: "[^"]+"$',
        rewrite=lambda m: f'{m.group(0)}\n{m.group(1)}unwatched-release: "v1.0.0"',
        catches="an installer-action input naming a tool release with no Renovate customManager "
        "watching it",
        expect_output="unwatched-release",
    ),
    Control(
        gate="check-version-pins.py",
        path="packages/eval-runner/Dockerfile",
        # Derived for the same reason as the workflow control above: the line
        # it sits on holds a kubectl release Renovate moves.
        anchor=r"(?m)^ARG KUBECTL_VERSION=\S+$",
        rewrite=lambda m: f"{m.group(0)}\nARG UNWATCHED_TOOL_VERSION=1.0.0",
        catches="a tool the eval-runner image downloads, pinned as a build arg no Renovate "
        "customManager watches. This proves the gate reads that Dockerfile at all, which a "
        "control over the workflows cannot",
        expect_output='UNWATCHED_TOOL_VERSION',
    ),
    Control(
        gate="check-version-pins.py",
        path="renovate.json",
        before='"managerFilePatterns": ["/^\\\\.github/(workflows/[^/]+|actions/[^/]+/action)\\\\.ya?ml$/"]',
        after='"managerFilePatterns": ["/^\\\\.github/workflows/[^/]+\\\\.ya?ml$/"]',
        catches="a manager whose file patterns stop reaching a file its regex still matches: the "
        "trivy release the image scan pins inside its composite action. Renovate applies a "
        "manager only to the files its managerFilePatterns select, so the pin goes unwatched "
        "while its text still matches. This also proves the gate reads .github/actions/",
        expect_output="image-scan/action.yml: aquasecurity/trivy",
    ),
    Control(
        gate="check-version-pins.py",
        path="renovate.json",
        before="GITLEAKS_VERSION:",
        after="GITLEAKS_VERSION_NEVER_MATCHES:",
        catches="a manager whose regex stops matching its pin. This proves the gate READS "
        "renovate.json and applies its real regexes rather than restating the rule — a gate "
        "carrying its own copy would still report the pin covered. An earlier version of this "
        "control renamed depNameTemplate instead and passed, because a rename leaves the "
        "matchStrings intact and coverage genuinely unchanged: the control was wrong, not the gate",
        expect_output='GITLEAKS_VERSION',
    ),
    Control(
        gate="check-version-pins.py",
        path="renovate.json",
        before='"ZIZMOR_VERSION:',
        after='"ZIZMOR_VERSION_RULE_DELETED_BY_CONTROL:',
        expect_output="ZIZMOR_VERSION",
        catches="a manager whose matchStrings stop matching their pin. Deleting the RULE must make "
        "the gate fail rather than fall back to an empty pattern — an empty pattern matches nothing "
        "and passes everything, the empty-enumeration failure wearing different clothes. An earlier "
        "form of this control renamed depNameTemplate and left matchStrings intact: the edit landed, "
        "the bytes changed, and the meaning did not, so the gate's pass was correct and the CONTROL "
        "was the thing at fault",
    ),
    Control(
        gate="check-version-pins.py",
        path="renovate.json",
        before='"matchFileNames": ["packages/pricing/package.json"],\n      "matchUpdateTypes": [',
        after='"matchFileNames": ["packages/pricing/package.json"],\n      "matchUpdateTypesDroppedByControl": [',
        expect_output="packages/pricing/package.json",
        catches="a packageRule that selects a workspace package.json by file name and names no "
        "update types, so it takes lock file maintenance. Renovate then refreshes the whole shared "
        "pnpm-lock.yaml on that rule's branch and weekday schedule, beside the workspace-wide "
        "refresh. The rename leaves the rule's file and group intact and removes only the update "
        "types, which is the one difference between the rule that splits the lockfile and the one "
        "that does not",
    ),
    Control(
        gate="check-npm-packages.py",
        path="packages/pricing/package.json",
        before='  "repository": {',
        after='  "repositoryRemovedByControl": {',
        catches="a public package that names no repository, which the registry refuses to publish "
        "with provenance. The rename leaves the object in place and takes away only the key the "
        "registry reads",
        expect_output="@nanohype/eks-agent-pricing (packages/pricing)\n    repository is None",
    ),
    Control(
        gate="check-npm-packages.py",
        path="packages/client/package.json",
        before='"registry": "https://registry.npmjs.org/"',
        after='"registry": "https://npm.pkg.github.com/"',
        catches="a public package that publishes to a registry other than npm's, where neither "
        "trusted publishing nor its provenance applies",
        expect_output="publishConfig.registry is 'https://npm.pkg.github.com/'",
    ),
    Control(
        gate="check-npm-packages.py",
        path="packages/core/package.json",
        before='"url": "https://github.com/nanohype/eks-agent-platform.git"',
        after='"url": "https://github.com/nanohype/another-repository.git"',
        catches="a public package naming a repository other than this one, whose provenance the "
        "registry refuses because the statement names the repository the workflow ran in",
        expect_output="repository.url is 'https://github.com/nanohype/another-repository.git'",
    ),
    Control(
        gate="check-npm-packages.py",
        path="packages/client/package.json",
        before='"name": "@nanohype/eks-agent-client"',
        after='"name": "@nanohype/client"',
        catches="a public package named outside @nanohype/eks-agent-*. The sdk-v publish takes "
        "every public workspace member whatever it is named, so it would go out under that name, "
        "a package this repository does not release",
        expect_output="name is '@nanohype/client', not @nanohype/eks-agent-<name>",
    ),
    Control(
        gate="check-npm-packages.py",
        path="examples/blank-tenant/package.json",
        before='"private": true',
        after='"private": false',
        catches="a workspace member outside packages/ made public. pnpm and changeset publish read "
        "every glob in pnpm-workspace.yaml, so an example published by mistake is held to the same "
        "rules as the SDK packages, its name first: it would go out as @eks-agent-example/blank-tenant",
        expect_output="@eks-agent-example/blank-tenant (examples/blank-tenant)\n"
        "    name is '@eks-agent-example/blank-tenant', not @nanohype/eks-agent-<name>",
    ),
    # The scope gate's verdict is its exit status, as with `git diff --quiet`:
    # 1 means a changed path is an image input and the image has to be built. It
    # reads the working tree against HEAD by default, so the mutation IS the
    # change it classifies. The failure it exists to prevent is the quiet one —
    # an input change scoped out, so CI builds nothing and passes — so the
    # eval-runner reject control edits a package the image reaches only through
    # the workspace graph, never by name, and the operator and sandbox-worker
    # ones each edit a file in that image's build context.
    Control(
        gate="check-image-scope.py",
        path="packages/pricing/src/index.ts",
        before="import bedrockPricing from './data/bedrock-pricing.json' with { type: 'json' };",
        after="import bedrockPricing from './data/bedrock-pricing.json' with { type: 'json' };\n"
        "// zzsynthetic-scope-control",
        args=["--image", "eval-runner"],
        catches="a change under a workspace package eval-runner depends on, which the image "
        "bundles and the eval-runner-image job therefore has to build",
        expect_output="in scope: packages/pricing/src/index.ts",
    ),
    Control(
        gate="check-image-scope.py",
        path="operators/cmd/main.go",
        before="\npackage main\n",
        after="\npackage main\n\n// zzsynthetic-scope-control\n",
        args=["--image", "operator"],
        catches="a change to operator source, which the operator image compiles and the "
        "operator-image job therefore has to build",
        expect_output="in scope: operators/cmd/main.go",
    ),
    Control(
        gate="check-image-scope.py",
        path="sandbox-worker/Dockerfile",
        before="# syntax=docker/dockerfile:1\n",
        after="# syntax=docker/dockerfile:1\n# zzsynthetic-scope-control\n",
        args=["--image", "sandbox-worker"],
        catches="a change to the sandbox-worker Dockerfile, which the sandbox-worker-image job "
        "therefore has to build",
        expect_output="in scope: sandbox-worker/Dockerfile",
    ),
    Control(
        gate="check-image-scope.py",
        path="docs/architecture/eval-gating-flow.md",
        before="# Architecture — Eval gating flow\n",
        after="# Architecture — Eval gating flow\n\nzzsynthetic-scope-control\n",
        args=["--list"],
        catches="a documentation-only change, which must NOT be scoped into any image build. The "
        "expected line names the planted path, so a gate that never saw the change cannot pass "
        "this control by reporting nothing to build",
        expect_output="out of scope: docs/architecture/eval-gating-flow.md",
        expect_reject=False,
    ),
    Control(
        gate="check-image-scope.py",
        path="operators/cmd/main.go",
        before="\npackage main\n",
        after="\npackage main\n\n// zzsynthetic-scope-control\n",
        args=["--image", "sandbox-worker", "--list"],
        catches="an operator change, which must NOT be scoped into the sandbox-worker build: each "
        "image job decides its own image, so a scope that let one image's inputs reach another "
        "would build every image on every change",
        expect_output="out of scope: operators/cmd/main.go",
        expect_reject=False,
    ),
    Control(
        gate="check-named-paths.py",
        path="README.md",
        before="## Layout",
        after="## Layout\n\nSee [the ledger](docs/zzsynthetic-control-marker/ledger.md).\n",
        catches="prose naming a repo path that does not exist — the claim documentation makes most "
        "often and the one that rots fastest. The marker is a synthetic token that appears nowhere "
        "in the tree: a realistic-looking path could already exist, and then present-after-mutating "
        "would prove nothing",
        expect_output='zzsynthetic-control-marker',
    ),
    Control(
        gate="check-named-paths.py",
        path="README.md",
        # Anchored at the FIRST line so the expected citation is deterministic.
        # Anchoring mid-file would make the assertion depend on how much prose
        # sits above it, and the control would then break on an unrelated edit —
        # a control that goes stale is a control that stops being run.
        before="# eks-agent-platform",
        after=(
            "<!-- filler -->\n<!-- filler -->\n<!-- filler -->\n"
            "[the ledger](docs/zzsynthetic-line-marker/ledger.md)\n\n# eks-agent-platform"
        ),
        expect_output="README.md:4",
        catches="a citation shifted off the violation's own line. Three comment lines sit above the "
        "broken reference, so a pattern anchored with a newline-spanning class would report one of "
        "THEM instead — a failure that does not announce itself, because the gate still rejects and "
        "only the line number is wrong. Asserting the line rather than the exit code makes this "
        "property survive a refactor to a different matching mechanism",
    ),
    Control(
        gate="check-model-tiers.py",
        path="operators/internal/agentctl/model_defaults.json",
        # Derived: the value is a model id, and the file's own instruction is to
        # bump model ids here. A literal anchor would be a control that expires
        # on the next model refresh — the edit this control is closest to.
        anchor=r'(?m)^(\s*)"default": "[^"]+",$',
        rewrite=lambda m: f'{m.group(1)}"default": "us.anthropic.claude-zzsynthetic-drifted-tier",',
        catches="the scaffolder's model tiers drifting from the org LLM policy — the drift that "
        "shipped a full generation behind while the file's own comment claimed it mirrored the "
        "standard. The marker is a synthetic id so it cannot already appear in the tree",
        expect_output='claude-zzsynthetic-drifted-tier',
    ),
    Control(
        gate="check-tenant-chart-artifacts.py",
        path="charts/tenant/values-staging.yaml",
        before="# Per-environment delta",
        after="account: 123456789012\n# Per-environment delta",
        catches="an estate literal reaching a chart value — an AWS account id written down where "
        "landing-zone outputs should plumb it. The delta files are exactly where someone reaches "
        "for one",
        expect_output='123456789012',
    ),
    Control(
        gate="check-chart-args.py",
        path="operators/cmd/main.go",
        before="\tflag.StringVar(&environment,",
        after="\t// zzsynthetic-commented-flag: flag.StringVar(&environment,",
        catches="a flag definition read from a COMMENT. Commenting one out left the chart passing a "
        "flag the binary no longer defines while this gate passed — and Go's flag package exits on "
        "an unknown argument, so every operator pod crashloops at startup, which is the exact "
        "failure the gate exists to prevent",
        expect_output="environment",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="terraform/components/kill-switch/main.tf",
        # The WHOLE resource, not just its `name` line. Commenting one line
        # leaves an aws_ssm_parameter with no resolvable name, which the gate
        # correctly refuses to evaluate — a different property from the one
        # under test here, and it exits 3 rather than rejecting.
        before="""resource "aws_ssm_parameter" "event_bus_name" {
  name  = "/eks-agent-platform/${var.cluster_name}/kill-switch/event_bus_name"
  type  = "String"
  value = aws_cloudwatch_event_bus.killswitch.name
  tags  = local.tags
}""",
        after="""# resource "aws_ssm_parameter" "event_bus_name" {
#   name  = "/eks-agent-platform/${var.cluster_name}/kill-switch/event_bus_name"
#   type  = "String"
#   value = aws_cloudwatch_event_bus.killswitch.name
#   tags  = local.tags
# }""",
        catches="an SSM producer read from a COMMENT. A commented-out publisher counted as "
        "publishing, so a parameter nobody writes read as written and the gate reported the "
        "contract whole",
        expect_output="kill-switch/event_bus_name",
    ),
    Control(
        gate="check-shell-portability.py",
        path="scripts/local-kx/uninstall.sh",
        before="set -euo pipefail",
        after="set -euo pipefail\nmapfile -t zzsynthetic_lines < /dev/null",
        catches="a bash 4 builtin in a script macOS will run on bash 3.2 — the class that shipped "
        "here as `declare -A` in the local-kx installer, aborting it before a single prerequisite "
        "was checked",
        expect_output="mapfile",
    ),
    Control(
        gate="check-shell-portability.py",
        path="scripts/local-kx/uninstall.sh",
        before="set -euo pipefail",
        after="set -euo pipefail\n# zzsynthetic: mapfile and declare -A are bash 4 builtins",
        catches="the construct appearing ONLY IN A COMMENT, which must NOT trip the gate. A gate "
        "that flagged it could not carry the prose warning about the class it enforces — the first "
        "thing it would reject is the sentence explaining it. This is the near-miss that proves the "
        "gate discriminates rather than merely rejects.",
        expect_output="use nothing newer than bash 3.2",
        expect_reject=False,
    ),
    Control(
        gate="no-placeholders.sh",
        path="charts/tenant/values.yaml",
        before="platform:",
        after="platform:\n  accountId: CHANGEME",
        catches="an unfilled fill-me sentinel reaching applied deploy configuration",
        expect_output='CHANGEME',
    ),
    Control(
        gate="check-doc-contracts.sh",
        path="README.md",
        before="## Layout",
        after="## Layout\n\nSee `terraform/components/agent-iam` for the tenant role.\n",
        catches="on-call prose pointing at a path this repo does not have",
        expect_output='agent-iam',
    ),
    Control(
        gate="check-doc-contracts.sh",
        path="terraform/components/cost-pipeline/main.tf",
        before='check "the_cost_allocation_tags_are_active"',
        after='check "zzsynthetic_renamed_check_block"',
        catches="a terraform check block renamed while the README still documents the old name — the "
        "operator sees a warning on every plan and the README cannot tell them whether it is "
        "expected. This control also exercises the gate's sed extraction path, which the README "
        "control does not reach: sed dialects differ between BSD and GNU, so an extraction that "
        "silently returns nothing would make the comparison vacuous on one platform",
        expect_output="zzsynthetic_renamed_check_block",
    ),
    Control(
        gate="check-doc-contracts.sh",
        path="charts/bedrock-egress/templates/networkpolicy-template.yaml",
        before="            - port: 4317\n",
        after="            - port: 4319\n",
        catches="the published egress reference opening an OTLP port the operator does not open. "
        "The namespace half of this reference was already compared and the ports beside it were "
        "not, so a reference allowing egress to the collector on a port nothing listens on was a "
        "valid NetworkPolicy, indistinguishable from a collector that is simply quiet, and the "
        "thing someone copies into a tenant policy",
        expect_output="4319",
    ),
    Control(
        gate="check-doc-contracts.sh",
        path="operators/Makefile",
        # Derived: Renovate moves this pin, so a literal would expire on its
        # schedule. v0.0.0 is a release no prose names, so every sentence that
        # names one has to be reported against it.
        anchor=r"(?m)^AI_GATEWAY_VERSION \?= v\S+$",
        rewrite=lambda m: "AI_GATEWAY_VERSION ?= v0.0.0",
        catches="the Envoy AI Gateway pin moved while the security notes and runbooks still send a "
        "cluster to the release it left, which no test installs any more",
        expect_output="other than v0.0.0",
    ),
    Control(
        gate="check-project-resources.py",
        path="operators/PROJECT",
        before="    kind: Tenant",
        after="    kind: TenantDeleted",
        catches="PROJECT declaring a kind with no CRD behind it — the file announcing an API that does not exist",
        expect_output='TenantDeleted',
    ),
    Control(
        gate="check-chart-args.py",
        path="charts/operator/templates/deployment.yaml",
        before="            - --leader-elect={{ .Values.leaderElection.enabled }}",
        after="            - --leader-elect={{ .Values.leaderElection.enabled }}\n            - --flag-the-binary-does-not-define=1",
        catches="the chart passing a flag the operator binary does not define — Go's flag package exits on it, "
        "so every pod crashloops at startup",
        expect_output='flag-the-binary-does-not-define',
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/rbac.yaml",
        before='  - apiGroups: [""]\n    resources: ["users"]\n    verbs: ["impersonate"]',
        after="",
        catches="a permission the kubebuilder markers generate that the hand-maintained chart ClusterRole omits — "
        "the operator then cannot do the thing its markers say it does",
        expect_output='impersonate',
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/rbac.yaml",
        before='  - apiGroups: [""]\n    resources: ["users"]\n    verbs: ["impersonate"]',
        after='  - apiGroups: [""]\n    resources: ["users"]\n    verbs: ["impersonate"]\n'
        '  - apiGroups: [""]\n    resources: ["nodes"]\n    verbs: ["list", "watch"]',
        catches="a grant added to the chart's ClusterRole that no kubebuilder marker generates and "
        "nothing accounts for. The gate's first direction only ever asked whether the chart keeps "
        "the markers' promises, so a permission the code never asks for could be added and kept "
        "indefinitely — nobody can remove it later, because nothing records why it is there",
        expect_output="nodes",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/rbac.yaml",
        before='    resources: ["deployments", "statefulsets"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]',
        after='    resources: ["deployments", "statefulsets"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete", "escalate"]',
        catches="a verb added to a resource the record already covers. Matching on group and resource alone "
        "would read the whole rule as accounted for, so any verb — escalate, or a bare wildcard — could be "
        "widened onto a grant whose record still describes the narrower one",
        expect_output="not escalate",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/rbac.yaml",
        before='    resourceNames: ["eks-agent-platform-tenant-sync", "eks-agent-platform-vcluster-sync"]\n'
        '    verbs: ["bind"]\n'
        "---\n",
        after='    resourceNames: ["eks-agent-platform-tenant-sync", "eks-agent-platform-vcluster-sync"]\n'
        '    verbs: ["bind"]\n'
        "---\n"
        "apiVersion: rbac.authorization.k8s.io/v1\n"
        "kind: ClusterRole\n"
        "metadata:\n"
        '  name: {{ include "operator.fullname" . }}-manager-vcluster\n'
        "rules:\n"
        '  - apiGroups: ["*"]\n'
        '    resources: ["*"]\n'
        '    verbs: ["*"]\n'
        "---\n",
        catches="a second ClusterRole carrying manager in its name. Resolving the role by returning the "
        "first match compares one role and says nothing about the rest, so this one — everything on "
        "everything — would be granted with no part of it compared against anything, and a decoy "
        "sorting ahead of the real role would be read in its place, blaming the real file for every "
        "permission it does carry",
        expect_output="manager-vcluster",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/rbac.yaml",
        before='    resourceNames: ["eks-agent-platform-tenant-sync", "eks-agent-platform-vcluster-sync"]\n'
        '    verbs: ["bind"]\n',
        after='    resourceNames: []\n    verbs: ["bind"]\n',
        catches="the operator's bind on the two sync ClusterRoles widened to every ClusterRole, "
        "cluster-admin included, here by an empty resourceNames, which Kubernetes reads as every name. "
        "Compared without resourceNames, bind on two names and bind on all of them read as the same "
        "grant, so the widening passed",
        expect_output="clusterroles",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/rbac.yaml",
        before='    resources: ["rolebindings"]\n    resourceNames: ["argocd-sync", "argocd-vcluster-sync"]\n'
        '    verbs: ["get", "update", "delete"]',
        after='    resources: ["rolebindings"]\n    verbs: ["get", "update", "delete"]',
        catches="the operator's read, replace and delete of RoleBindings widened from its own two sync "
        "bindings to every RoleBinding in the cluster, so a compromised operator could rewrite or remove "
        "any namespace's bindings, not only the ones it writes",
        expect_output="rolebindings",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='    resources: ["pods"]\n    verbs: ["get", "list", "watch", "create", "delete"]',
        after='    resources: ["pods", "pods/exec"]\n    verbs: ["get", "list", "watch", "create", "delete"]',
        catches="the tenant sync role granting exec into pods. Every Role a tenant ships "
        "is held within that role once Argo CD's sync impersonation is on, so a tenant could then grant "
        "itself a shell in another pod, the gateway's among them",
        expect_output="pods/exec",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='    resources: ["servicemonitors", "podmonitors", "prometheusrules"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n',
        after='    resources: ["servicemonitors", "podmonitors", "prometheusrules"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n'
        '  - apiGroups: ["external-secrets.io"]\n    resources: ["externalsecrets"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n',
        catches="the tenant sync role granting ExternalSecrets. The External Secrets controller reads "
        "Secrets Manager with its own role, and the catalog's ClusterSecretStore admits every namespace, "
        "so a tenant's ExternalSecret could read any secret that role can, another tenant's included",
        expect_output="external-secrets.io",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='    resources: ["servicemonitors", "podmonitors", "prometheusrules"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n',
        after='    resources: ["servicemonitors", "podmonitors", "prometheusrules"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n'
        '  - apiGroups: ["generators.external-secrets.io"]\n    resources: ["ecrauthorizationtokens"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n',
        catches="the tenant sync role granting an External Secrets generator, which sits in a group of "
        "its own under the same domain. A check of the one group would pass it, and a generator asks "
        "the External Secrets controller's identity for a credential",
        expect_output="generators.external-secrets.io",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='    resources: ["servicemonitors", "podmonitors", "prometheusrules"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n',
        after='    resources: ["servicemonitors", "podmonitors", "prometheusrules"]\n'
        '    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]\n'
        '  - apiGroups: ["generators.external-secrets.io"]\n    resources: ["passwords"]\n'
        '    verbs: ["create"]\n',
        catches="the tenant sync role granting a group the AppProject denies only through a glob, "
        "*.external-secrets.io. Argo CD matches each deny entry as a glob, and a gate that compared "
        "them as literal strings would hold the role out of no group a glob names",
        expect_output="generators.external-secrets.io passwords create: the AppProject denies this group",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='  name: eks-agent-platform-vcluster-sync\n  labels: {{- include "operator.labels" . | nindent 4 }}\n',
        after='  name: eks-agent-platform-vcluster-sync\n  labels:\n'
        '    {{- include "operator.labels" . | nindent 4 }}\n'
        '    agents.nanohype.dev/aggregate-to-tenant-sync: "true"\n',
        catches="the vcluster Application's ClusterRole labelled into the tenant sync role. The base role "
        "is unchanged, so a check of that role alone passes, while every tenant's sync identity, on both "
        "tiers, gains exec, attach and port-forward on pods through aggregation",
        expect_output="the tenant sync role",
    ),
    Control(
        gate="check-chart-rbac.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before="---\n# What the operator's vcluster Application writes into the tenant namespace: the\n",
        after="{{- if .Values.evalRuntime.rollouts.enabled }}\n---\n"
        "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata:\n  name: planted\n"
        "roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: ClusterRole\n"
        "  name: eks-agent-platform-vcluster-sync\n"
        "subjects:\n  - kind: Group\n    name: system:serviceaccounts\n{{- end }}\n"
        "---\n# What the operator's vcluster Application writes into the tenant namespace: the\n",
        catches="the operator chart binding a sync role itself. The operator binds each in one tenant "
        "namespace at a time, and this binding hands exec, Secrets and Roles in every namespace to every "
        "ServiceAccount, a vcluster's own among them. It sits behind a value that is off by default, "
        "where a gate that renders the defaults alone misses it",
        expect_output="ClusterRoleBinding planted binds it",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        before="repository: ghcr.io/nanohype/eks-agent-platform/operator",
        after="repository: ghcr.io/nanohype/eks-agent-platform/zzsynthetic-absent-image",
        catches="the chart naming an image no registry can serve. Controlled in ONLINE mode, "
        "because that is the half this violation belongs to — the offline mode deliberately does "
        "not consult a registry, so it cannot and should not catch this one",
        expect_output='zzsynthetic-absent-image',
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        # The tag is a value each eval-runner release moves, so the edit is
        # derived from the block's shape rather than quoted.
        anchor=r'(?m)^(    repository: ghcr\.io/nanohype/eks-agent-platform/eval-runner\n    tag: )"[^"]*"$',
        rewrite=lambda m: m.group(1) + '"latest"',
        args=["--offline"],
        catches="an image pinned to latest, which names whatever was pushed last rather than a release",
        expect_output="eval-runner:latest names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        before='  tag: "" # defaults to .Chart.AppVersion if empty',
        after='  tag: "zz-not-appversion" # defaults to .Chart.AppVersion if empty',
        args=["--offline"],
        catches="the operator image tag set to something other than appVersion, so the chart runs an "
        "operator other than the release its appVersion names",
        expect_output="operator:zz-not-appversion is not appVersion",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/files/eval-runtime/workflow-template.yaml",
        # One step's eval-runner literal given a tag of its own, so it no longer
        # holds the template's placeholder and Helm renders it as written. No
        # release is tagged zzsecond, whatever values.yaml holds.
        anchor=r"(?ms)^    - name: score\n.*?^\s+image: \S+$",
        rewrite=lambda m: re.sub(r":[^:/]+$", ":zzsecond", m.group(0)),
        args=["--offline"],
        catches="a files/ image literal that no longer holds the template's placeholder: that step "
        "runs the literal while the others run values.yaml's image, so one repository is named at "
        "two tags",
        expect_output="eval-runner is named at 2 tags",
    ),
    Control(
        gate="check-image-refs.py",
        path="operators/internal/controller/sandboxpool_reconcile.go",
        # The tag is a value each sandbox-worker release moves, so the edit is
        # derived from the constant's shape rather than quoted.
        anchor=r'(?m)^(const defaultSandboxWorkerImage = "ghcr\.io/[^":]+):[^":/]+"$',
        rewrite=lambda m: m.group(1) + '"',
        args=["--offline"],
        catches="an image constant compiled into the operator that names no tag, which a kubelet "
        "pulls as latest. The Go scan collects a ghcr.io string with or without a tag, so the "
        "constant reaches the rule instead of dropping out of the collection",
        expect_output="sandbox-worker names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        before="image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        after="sidecar:\n  image: docker.io/library/zzsynthetic-untagged\n\n"
        "image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        args=["--offline"],
        catches="an image written in values.yaml as one value rather than a block of repository and "
        "tag. The block reader passes over it, so the plain-value reader is what brings it to the "
        "release rules",
        expect_output="docker.io/library/zzsynthetic-untagged names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        before="image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        after="sidecar:\n  image: {repository: docker.io/library/zzsynthetic-untagged}\n\n"
        "image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        args=["--offline"],
        catches="an image written in values.yaml as a flow mapping of repository and tag on one "
        "line. The plain-value reader leaves a flow collection alone and the block reader wants a "
        "block, so the flow reader is what brings it to the release rules",
        expect_output="docker.io/library/zzsynthetic-untagged names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        before="image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        after="sidecar:\n  image:  # zzsynthetic\n    repository: docker.io/library/zzsynthetic-untagged\n\n"
        "image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        args=["--offline"],
        catches="an image block in values.yaml whose header line carries a comment. A reader that "
        "wants the header to end at its colon passes over the block, and the image with it",
        expect_output="docker.io/library/zzsynthetic-untagged names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        before="image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        after="sidecar:\n  image:\n# zzsynthetic: a comment at column 0, first in the block\n"
        "    repository: docker.io/library/zzsynthetic-untagged\n\n"
        "image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        args=["--offline"],
        catches="an image block in values.yaml whose first line under the header is a comment at "
        "column 0. A reader that ends the block at the first line not indented under the header "
        "passes over the block, and the image with it",
        expect_output="docker.io/library/zzsynthetic-untagged names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/values.yaml",
        before="image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        after="sidecar:\n  image:\n    repository: docker.io/library/zzsynthetic-untagged\n"
        "    extra:\n      tag: \"1.0\"\n\n"
        "image:\n  repository: ghcr.io/nanohype/eks-agent-platform/operator\n",
        args=["--offline"],
        catches="an image block whose only tag is nested under another key. The template reads the "
        "block's own tag, which is absent, so a reader taking the deeper one passes an image that "
        "names no release",
        expect_output="docker.io/library/zzsynthetic-untagged names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="charts/operator/templates/deployment.yaml",
        before='          image: {{ include "operator.image" . }}\n',
        after='          image: {{ include "operator.image" . }}\n'
        "        - image: docker.io/library/zzsynthetic-untagged\n"
        "          name: zzsynthetic\n",
        args=["--offline"],
        catches="an image written straight into a template, as a sequence item's first key. Helm "
        "renders it as written, with no values.yaml entry for any other reader to find",
        expect_output="docker.io/library/zzsynthetic-untagged names no release",
    ),
    Control(
        gate="check-image-refs.py",
        path="operators/internal/controller/sandboxpool_reconcile.go",
        # Placed beside the default image's constant, whose tag each
        # sandbox-worker release moves, so the edit is derived from its shape.
        anchor=r'(?m)^const defaultSandboxWorkerImage = "[^"]+"$',
        rewrite=lambda m: m.group(0) + '\n\nconst zzSyntheticImage = "docker.io/library/zzsynthetic:latest"',
        args=["--offline"],
        catches="an image constant compiled into the operator that names a registry other than "
        "ghcr.io. The Go scan reads any registry's host with a tag, so a third-party pin reaches "
        "the release rules too",
        expect_output="docker.io/library/zzsynthetic:latest names no release",
    ),
    Control(
        gate="check-crd-instantiation.py",
        # SandboxPool, not Platform. Renaming Platform plants TWO violations —
        # the kind stops being instantiated AND every platformRef in the render
        # is orphaned — so the gate rejects on the orphan it reaches first and
        # never evaluates the planted one, while the floor scores the rejection
        # as a catch. Nothing references a SandboxPool, so renaming it changes
        # exactly the fact under test.
        path="charts/tenant/templates/sandboxpool.yaml",
        before="kind: SandboxPool",
        after="kind: SandboxPoolTypo",
        catches="a shipped CRD kind that nothing instantiates, or a rendered CR whose kind does not exist",
        expect_output="SandboxPool is a shipped CRD kind",
    ),
    Control(
        gate="check-chart-crd-parity.py",
        path="charts/tenant/templates/platform.yaml",
        before="    extraPolicyArns: {{- toYaml .Values.identity.extraPolicyArns | nindent 6 }}",
        after="    extraPolicyArns: {{- toYaml .Values.identity.extraPolicyArns | nindent 6 }}\n    notACrdField: true",
        catches="the tenant chart emitting a field the Platform CRD would reject at admission",
        expect_output='notACrdField',
    ),
    Control(
        gate="check-cr-admissibility.py",
        path="examples/blank-tenant/platform.yaml",
        before="  identity:\n    allowedModelFamilies:\n      - anthropic\n",
        after="  identity:\n    allowedModelFamilies:\n      - anthropic\n"
        "  datastores:\n"
        "    - name: main\n"
        "      kind: objectStore\n"
        "    - name: main\n"
        "      kind: queue\n",
        catches="a worked example the API server refuses whole. Both datastores carry every required "
        "property and declare nothing undeclared, so a reading built from `required` and pruning "
        "admits it; the list is keyed on name and the apiserver answers `Duplicate value`. This is "
        "the tree a person copies from, and it was read by no gate at all",
        expect_output="spec.datastores[1]",
    ),
    Control(
        gate="check-cr-admissibility.py",
        path="scripts/crd_admissibility.py",
        before='    list_type = schema.get("x-kubernetes-list-type")\n    if list_type == "set":',
        after='    list_type = None\n    if list_type == "set":',
        catches="the shared reading losing a rule. Narrowing it back to what one of the earlier "
        "readings knew leaves every example passing — the defect is in no example — and the corpus "
        "is what notices, because a fixture declares what the API server does and the reading no "
        "longer says it",
        expect_output="does not report it",
    ),
    Control(
        gate="check-editorconfig.py",
        path="operators/Makefile",
        before=".PHONY: vet\nvet: ## go vet\n",
        after=".PHONY: vet \nvet: ## go vet\n",
        catches="trailing whitespace in a file no formatter owns. gofmt reads the Go sources beside "
        "it and biome reads none of this, so .editorconfig is the only thing that declares the rule "
        "and this is the only thing that reads it",
        expect_output="trailing whitespace",
    ),
    Control(
        gate="check-workflow-triggers.py",
        path=".github/workflows/pr-title.yaml",
        before="    types: [opened, edited, synchronize, reopened]",
        after="    types: [opened, synchronize, reopened]",
        catches="a gate on PR metadata that stops subscribing to the event which changes it — it then runs once "
        "on open, goes red, and fixing the title never re-triggers it",
        expect_output='edited',
    ),
    Control(
        gate="check-eval-workflow.py",
        path="charts/operator/files/eval-runtime/workflow-template.yaml",
        before="  securityContext:",
        after="  removedSecurityContext:",
        catches="the eval WorkflowTemplate losing the securityContext that lets its pods pass "
        "PodSecurity `restricted` admission — every step pod is then REJECTED, and nothing about "
        "the YAML is malformed",
        expect_output='securityContext',
    ),
    Control(
        gate="check-eval-workflow.py",
        path="charts/operator/templates/eval-runtime/namespace.yaml",
        before="    pod-security.kubernetes.io/warn-version: {{ . | quote }}",
        after="    pod-security.kubernetes.io/warn-version-dropped-by-control: {{ . | quote }}",
        catches="the eval namespace naming a Pod Security version on some of its enforce, audit and "
        "warn labels and not the others: admission then enforces one release's restricted profile "
        "while warning and auditing by another's, and the version value still looks applied",
        expect_output="warn-version",
    ),
    # The splice this gate exists for: the score step writing its results
    # parameter, which carries model replies, through a single-quoted echo in
    # its script source.
    Control(
        gate="check-argo-script-splices.py",
        path="charts/operator/files/eval-runtime/workflow-template.yaml",
        before='          run_id="$(date -u +%Y%m%dT%H%M%SZ)-{{workflow.uid}}"\n',
        after="          echo '{{inputs.parameters.results-json}}' > /tmp/results.json\n"
        '          run_id="$(date -u +%Y%m%dT%H%M%SZ)-{{workflow.uid}}"\n',
        catches="a step input spliced into script source — a model reply holding a single quote "
        "then runs as shell in a pod holding the Platform's eval role and kubectl, and helm lint, "
        "kubeconform and the PodSecurity gate all pass the template",
        expect_output="{{inputs.parameters.results-json}} in template score script.source",
    ),
    Control(
        gate="check-runtime-contract.py",
        path="charts/operator/files/eval-runtime/workflow-template.yaml",
        before="model-route-api",
        after="model-route-api-renamed",
        catches="the WorkflowTemplate declaring a route parameter under a name the reconciler does "
        "not supply — the chart and the binary are versioned separately, so this is exactly the "
        "drift that leaves every other gate green",
        expect_output='model-route-api',
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="func (r *PlatformReconciler) readSSMParameter(",
        after="func (r *PlatformReconciler) zzSyntheticSSMRead(ctx context.Context) {\n"
        "\t_, _ = r.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(\"/eks-agent-platform/zz\")})\n"
        "}\n\n"
        "func (r *PlatformReconciler) readSSMParameter(",
        catches="an SSM read built inline, in a function that neither the Config.assign arms nor "
        "the *ParamPath builders account for. Its key never reaches the list landing-zone checks, "
        "so it can go unpublished with every check green",
        expect_output="zzSyntheticSSMRead reads through GetParameter",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="func (r *PlatformReconciler) readSSMParameter(",
        after="func (r *PlatformReconciler) zzSyntheticSSMSweep() *ssm.GetParametersByPathPaginator {\n"
        "\treturn ssm.NewGetParametersByPathPaginator(r.SSM, &ssm.GetParametersByPathInput{})\n"
        "}\n\n"
        "func (r *PlatformReconciler) readSSMParameter(",
        catches="an SSM read through a paginator, which reads with no GetParametersByPath call in "
        "sight. The operator's client satisfies the paginator, so a sweep can be built anywhere",
        expect_output="zzSyntheticSSMSweep reads through NewGetParametersByPathPaginator",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="func (r *PlatformReconciler) readSSMParameter(",
        after="func (r *PlatformReconciler) zzSyntheticSSMHistory(ctx context.Context, c *ssm.Client) {\n"
        "\t_, _ = c.GetParameterHistory(ctx, &ssm.GetParameterHistoryInput{Name: aws.String(\"/eks-agent-platform/zz\")})\n"
        "}\n\n"
        "func (r *PlatformReconciler) readSSMParameter(",
        catches="an SSM read through GetParameterHistory, which serves every version's value. The "
        "operator's client does not declare it, so the read comes through a client of its own, and "
        "its key reaches the list landing-zone checks no more than an inline GetParameter's does",
        expect_output="zzSyntheticSSMHistory reads through GetParameterHistory",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="func (r *PlatformReconciler) readSSMParameter(",
        after="func (r *PlatformReconciler) zzSyntheticSSMHistoryPages(c *ssm.Client) *ssm.GetParameterHistoryPaginator {\n"
        "\treturn ssm.NewGetParameterHistoryPaginator(c, &ssm.GetParameterHistoryInput{})\n"
        "}\n\n"
        "func (r *PlatformReconciler) readSSMParameter(",
        catches="an SSM read through the paginator over GetParameterHistory, which reads with no "
        "GetParameterHistory call in sight",
        expect_output="zzSyntheticSSMHistoryPages reads through NewGetParameterHistoryPaginator",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        # Just after readSSMParameter's body, where a read would once have been
        # credited to the function before it, a known reader.
        before="// ensureDatastorePolicy reconciles the datastore-access inline policy on a tenant\n",
        after="var zzSyntheticSSMInit, _ = zzSyntheticClient.GetParameter(context.Background(), "
        "&ssm.GetParameterInput{Name: aws.String(\"/eks-agent-platform/zz\")})\n\n"
        "// ensureDatastorePolicy reconciles the datastore-access inline policy on a tenant\n",
        catches="an SSM read in a package-level initializer, outside every function's body. Placed "
        "after a known reader, it would pass as that reader's own read, and its key would never "
        "reach the list landing-zone checks",
        expect_output="(outside any function) reads through GetParameter",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="func (r *PlatformReconciler) readSSMParameter(",
        after="func (r *PlatformReconciler) zzSyntheticSSMValue(ctx context.Context) {\n"
        "\tget := r.SSM.GetParameter\n"
        "\t_, _ = get(ctx, &ssm.GetParameterInput{Name: aws.String(\"/eks-agent-platform/zz\")})\n"
        "}\n\n"
        "func (r *PlatformReconciler) readSSMParameter(",
        catches="an SSM read through the client's method taken as a value, which reads with no call "
        "of GetParameter in sight",
        expect_output="zzSyntheticSSMValue reads through GetParameter",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="func (r *PlatformReconciler) readSSMParameter(",
        after="func (r *PlatformReconciler) zzSyntheticSSMCaller(ctx context.Context, clusterName string) {\n"
        "\t_, _ = r.readSSMParameter(ctx, \"/eks-agent-platform/\"+clusterName+\"/zz/new-key\")\n"
        "}\n\n"
        "func (r *PlatformReconciler) readSSMParameter(",
        catches="a known reader handed a key built inline by a new caller. The read is in a reader "
        "the gate knows, and the key reaches no *ParamPath builder, so it never reaches the list "
        "landing-zone checks",
        expect_output="which is not a *ParamPath builder's result alone",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="r.readSSMParameter(ctx, masterSecretParamPath(clusterName, p.Name, d.Name))",
        after="r.readSSMParameter(ctx, masterSecretParamPath(clusterName, p.Name, d.Name)+\"/zzsynthetic\")",
        catches="a *ParamPath builder's result with more appended before a known reader reads it. "
        "The builder names one key and the reader reads another, which reaches no list",
        expect_output="which is not a *ParamPath builder's result alone",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="func (r *PlatformReconciler) readSSMParameter(",
        after="func (r *PlatformReconciler) zzSyntheticSSMReader() any {\n"
        "\treturn r.readSSMParameter\n"
        "}\n\n"
        "func (r *PlatformReconciler) readSSMParameter(",
        catches="a known reader taken as a value, whose calls then pass keys the gate cannot find",
        expect_output="takes readSSMParameter as a value",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/operatorconfig/config.go",
        before="return readOptional(ctx, ssmClient, clusterPrefix(clusterName)+ampEndpointKey)",
        after="return readOptional(ctx, ssmClient, clusterPrefix(clusterName)+zzSyntheticKey)",
        catches="a reader handed the cluster's prefix and a const no Config.assign arm decodes, so "
        "its key never reaches the list landing-zone checks",
        expect_output="whose zzSyntheticKey is not a const a Config.assign arm decodes",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/operatorconfig/config.go",
        before='"agent-iam/guardrail_version"}',
        after='"agent-iam/guardrail_version", "zzsynthetic/key"}',
        catches="a key added to a reader's list that no Config.assign arm decodes, so it never "
        "reaches the list landing-zone checks",
        expect_output="BaselineGuardrail reads zzsynthetic/key, which no Config.assign arm decodes",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="operators/internal/controller/platform_datastore_policy.go",
        before="out, err := r.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path)})",
        after="var out *ssm.GetParameterOutput\n\tvar err error",
        catches="a reader KNOWN_READERS still names after its SSM read moved elsewhere. The entry "
        "would excuse whatever read next takes the function's name",
        expect_output="KNOWN_READERS names functions that no longer read SSM",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="terraform/components/kill-switch/main.tf",
        # A parameter ADDED beside the others, not one renamed. Renaming a
        # published key also leaves the operator decoding a key nothing writes,
        # and the gate reports that first and stops, so the rename never reaches
        # the orphan check this control exists for.
        before='resource "aws_ssm_parameter" "event_bus_name" {',
        after='resource "aws_ssm_parameter" "zzsynthetic_orphan" {\n'
              '  name  = "/eks-agent-platform/${var.cluster_name}/kill-switch/zzsynthetic_orphan"\n'
              '  type  = "String"\n'
              '  value = aws_cloudwatch_event_bus.killswitch.name\n'
              '}\n\n'
              'resource "aws_ssm_parameter" "event_bus_name" {',
        catches="an SSM parameter published under a name no consumer reads — the operator ignores "
        "keys it does not recognise, so an orphaned contract looks exactly like a working one",
        expect_output="kill-switch/zzsynthetic_orphan",
    ),
    Control(
        gate="check-leaf-input-parity.py",
        path="terraform/live/development-platform/agent-egress/terragrunt.hcl",
        # Derived: the input's value is each environment's to move, and the
        # property under test is that the input is set at all.
        anchor=r"(?m)^  enable_waf +=[^\n]*\n",
        rewrite=lambda m: "",
        catches="one environment dropping an input its siblings set — three environments run the same "
        "component, so a decision one of them makes is a decision all of them have to make",
        expect_output='enable_waf',
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="scripts/vcluster-render-inventory.txt",
        before="apps/v1 StatefulSet vcluster",
        after="apps/v1 StatefulSet vcluster-renamed",
        catches="the recorded vcluster render inventory drifting from what the pinned chart actually "
        "renders for the values the operator emits",
        expect_output='vcluster',
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='"pods/portforward", "pods/exec", "persistentvolumeclaims"]',
        after='"pods/portforward", "persistentvolumeclaims"]',
        catches="the vcluster Application's Argo CD sync identity losing a grant the vcluster chart's host Role "
        "carries. Once sync impersonation is on, Kubernetes refuses a Role that grants more than its "
        "writer holds, so the Platform's vcluster Application would never install",
        expect_output="pods/exec",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='    resources: ["serviceaccounts"]\n'
        '    verbs: ["create", "delete", "patch", "update", "get", "list", "watch"]',
        after='    resources: ["serviceaccounts"]\n'
        '    verbs: ["create", "delete", "patch", "update", "get", "list", "watch"]\n'
        '  - apiGroups: [""]\n    resources: ["nodes"]\n    verbs: ["get", "list"]',
        catches="the vcluster Application's sync role granting more than the vcluster chart needs. "
        "The vcluster Application's identity holds it in the tenant namespace, and a check that asks "
        "only whether the needed grants are there passes any addition",
        expect_output="adds grants",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="renovate.json",
        # Derived: the range moves with the cluster version target. 1.34
        # renders the pinned chart's host Role without pods/resize, which it
        # grants from 1.35, so the planted range is a defect while the target
        # is 1.35 or later. Below that the gate would pass it, and the harness
        # would report this control as failing open.
        anchor=r'"allowedVersions": "/\^v\d+\\\\\.\d+\\\\\./"',
        rewrite=lambda m: '"allowedVersions": "/^v1\\\\.34\\\\./"',
        catches="the vcluster chart rendered for a Kubernetes other than the cluster version target. "
        "Its host Role differs by minor, so a render at helm's own default could hold the vcluster "
        "tier's sync identity to grants the cluster's chart never asks for, or miss ones it does",
        expect_output="pods/resize",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before='  - apiGroups: ["apps"]\n    resources: ["statefulsets"]\n'
        '    verbs: ["get", "create", "update", "patch", "delete"]',
        after='  - apiGroups: ["apps"]\n    resources: ["statefulsets"]\n'
        '    verbs: ["get", "update", "patch"]',
        catches="the vcluster Application's sync identity unable to create or prune the chart's "
        "StatefulSet. The host Role it also holds grants StatefulSets every verb but those two, so a "
        "check of the host Role's grants alone passes while the vcluster never installs",
        expect_output="statefulsets create",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="charts/operator/templates/tenant-sync-rbac.yaml",
        before="  name: eks-agent-platform-vcluster-sync\n"
        '  labels: {{- include "operator.labels" . | nindent 4 }}\n',
        after="  name: eks-agent-platform-vcluster-sync\n"
        '  labels: {{- include "operator.labels" . | nindent 4 }}\n'
        "aggregationRule:\n  clusterRoleSelectors:\n"
        '    - matchLabels:\n        agents.nanohype.dev/aggregate-to-vcluster-sync: "true"\n',
        catches="the vcluster Application's sync role made aggregated. The API server then replaces its "
        "rules with those of every ClusterRole the selector matches, so a check of the template's rules "
        "passes while any chart that labels a ClusterRole widens the identity",
        expect_output="aggregationRule",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="scripts/check-vcluster-chart.py",
        before='    "StatefulSet": "statefulsets",\n',
        after="",
        catches="a kind the vcluster chart renders that the gate cannot name the resource of. The gate "
        "would otherwise leave that kind out of the verbs the installing identity must hold, and pass",
        expect_output="renders a StatefulSet",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before='\t\t"exportKubeConfig": map[string]interface{}{\n',
        after='\t\t"rbac": map[string]interface{}{"clusterRole": map[string]interface{}{"enabled": true}},\n'
        '\t\t"exportKubeConfig": map[string]interface{}{\n',
        catches="the vcluster granted a ClusterRole on the host. The vcluster tier's Platform project "
        "admits every cluster-scoped kind on the premise that what a tenant writes inside its vcluster "
        "stays there, which a syncer holding cluster-wide rights on the host could break",
        expect_output="across the cluster",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before='\t\t"exportKubeConfig": map[string]interface{}{\n',
        after='\t\t"platform": map[string]interface{}{"apiKey": map[string]interface{}{"namespace": "kube-system"}},\n'
        '\t\t"exportKubeConfig": map[string]interface{}{\n',
        catches="the vcluster granted a Role in a host namespace that is not its tenant's. The chart binds "
        "one wherever its platform key's namespace points, as a Role and RoleBinding, kinds the gate "
        "already expects, and the inventory lists an object's name without its namespace",
        expect_output="in namespace kube-system",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/cmd/main.go",
        before='vclusterChartVersion = "',
        after='vclusterChartVersion = "9',
        catches="an operator given no chart version installing one the gate never renders. What the chart "
        "grants on the host changes by version: from the same values, 0.35.2 binds the syncer a ClusterRole "
        "that writes VolumeSnapshotContents, and the operator chart's pin does not",
        expect_output="installs vcluster@9",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/cmd/main.go",
        before='os.Getenv("AGENTS_VCLUSTER_CHART_VERSION")',
        after='"9"',
        catches="the version flag given a default of its own, which an operator given no chart version "
        "installs before it reaches the fallback the gate holds to the pin",
        expect_output='defaults --vcluster-chart-version to "9"',
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="charts/operator/templates/deployment.yaml",
        before="--vcluster-chart-version={{",
        after="--vcluster-chart-version=9{{",
        catches="the operator's Deployment passing a chart version other than the one values.yaml pins. "
        "The operator installs what it is passed, so a gate that rendered the pin would judge a chart no "
        "cluster runs",
        expect_output="vcluster@9",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before=VCLUSTER_DEPLOYS,
        after=vcluster_deploys_on_host(
            "apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata: {name: vc-vcluster}\n"
            "roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: cluster-admin}\n"
            "subjects: [{kind: ServiceAccount, name: vc-vcluster, namespace: tenants-demo}]\n"
        ),
        catches="the vcluster bound to a ClusterRole inside its tenant namespace. Kubernetes authorizes a "
        "request for a Namespace object in that namespace, so such a binding can reach the tenant's own, "
        "whose Pod Security label holds every pod the vcluster puts on the host",
        expect_output="whose rules may reach the tenant's Namespace object",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before='\t\t"exportKubeConfig": map[string]interface{}{\n',
        after='\t\t"rbac": map[string]interface{}{"role": map[string]interface{}{"extraRules": []interface{}{'
        'map[string]interface{}{"apiGroups": []interface{}{""}, "resources": []interface{}{"namespaces"}, '
        '"verbs": []interface{}{"patch"}}}}},\n'
        '\t\t"exportKubeConfig": map[string]interface{}{\n',
        catches="the vcluster's own Role granting on namespaces, which reaches the tenant's Namespace "
        "object though the Role and its binding are the ones the inventory expects",
        expect_output="Role vc-vcluster grants on namespaces",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before=VCLUSTER_DEPLOYS,
        after=vcluster_deploys_on_host(
            "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: planted, namespace: kube-system}\n"
        ),
        catches="the vcluster chart writing an object to a host namespace that is not its tenant's. The "
        "inventory lists an object's kind and name, and a kind it already lists needs no new grant",
        expect_output="ConfigMap planted is written to namespace kube-system",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before=VCLUSTER_DEPLOYS,
        after=vcluster_deploys_on_host("apiVersion: v1\nkind: ServiceAccount\nmetadata: {name: vc-vcluster}\n"),
        catches="an object the inventory lists rendered a second time. Argo CD installs the last of two "
        "objects with one kind and name, so the second says what it likes under a name already reviewed",
        expect_output="ADDED    v1 ServiceAccount vc-vcluster",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before=VCLUSTER_DEPLOYS,
        after=vcluster_deploys_on_host(
            "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: planted}\n"
            "items:\n  - apiVersion: v1\n    kind: Namespace\n    metadata: {name: planted}\n"
        ),
        catches="a rendered object that carries others in a list of items. Argo CD takes any object with "
        "one as a list and writes its items, which a gate reading the object's own kind never sees",
        expect_output="ConfigMap planted carries a list of items",
    ),
    Control(
        gate="check-vcluster-chart.py",
        path="operators/internal/controller/vcluster.go",
        before='\t\t"exportKubeConfig": map[string]interface{}{\n',
        after='\t\t"rbac": map[string]interface{}{"clusterRole": map[string]interface{}{"enabled": true}},\n'
        '\t\t"exportKubeConfig": map[string]interface{}{\n',
        args=["--write"],
        catches="a render that reaches the host past the tenant namespace recorded as the expected one. "
        "--write is how a reviewed change of the object set is accepted, and no review of names shows what "
        "a binding grants",
        expect_output="is left as it was: --write records no such render",
    ),
    Control(
        gate="check-chart-version-bump.py",
        path="charts/operator/Chart.yaml",
        # Derived, and this is the control that taught the distinction: it
        # anchored on the literal version and went vacuous on the first bump
        # after it was written — reported not as "the control expired" but as an
        # anchor failure on a security change that had nothing to do with it.
        #
        # 0.0.0 is chosen so the rejection does not depend on what the base
        # branch says. It is either strictly below the published version, which
        # is the backwards case, or equal to it, which is the no-bump case. Both
        # are rejections, so the mutation cannot become a no-op by the chart
        # moving underneath it.
        anchor=r"(?m)^version: \d+\.\d+\.\d+$",
        rewrite=lambda m: "version: 0.0.0",
        catches="packaged chart content changing while the chart version stays put — an OCI tag is "
        "mutable, so the second push silently replaces the bytes behind a version already deployed",
        expect_output="0.0.0",
    ),
    # Two spellings, two code paths. `permissions: write-all` is a STRING at the
    # top level and `{id-token: write}` is a mapping; a gate that only walks the
    # mapping form passes the broader grant of the two.
    Control(
        gate="check-workflow-permissions.py",
        path=".github/workflows/ci.yaml",
        before="\npermissions:\n  contents: read\n",
        after="\npermissions:\n  contents: read\n  id-token: write\n",
        catches="an OIDC-token grant moved to workflow level, where it applies to every job "
        "added afterwards — so the diff that acquires the cloud role contains no permission change. "
        "zizmor's DEFAULT persona exits 0 on this input and --persona=auditor exits 14",
        expect_output="id-token",
    ),
    Control(
        gate="check-workflow-permissions.py",
        path=".github/workflows/pr-title.yaml",
        before="\npermissions:\n  contents: read\n  pull-requests: read   # read the pull request title this validates\n",
        after="\npermissions: write-all\n",
        catches="the string spelling of a total grant, which a gate walking only the mapping "
        "form reads as no permissions at all",
        expect_output="write-all",
    ),
    # The gate that guards the guard. Dropping a job from the needs list is the
    # silent half of this class: the job still runs and still goes red, and the
    # merge button stays enabled beside it.
    Control(
        gate="check-merge-gate.py",
        path=".github/workflows/ci.yaml",
        before="        named-paths,\n",
        after="",
        catches="a job that runs on pull requests dropped from the merge gate's needs list, "
        "where it reports failures into a UI that ignores them",
        expect_output="named-paths",
    ),
    # An ACCEPT control. The stripper chained two single-syntax passes, so a `#`
    # comment mentioning an S3 key prefix had its `/*` read as a block-comment
    # opener and 130 lines of live Terraform vanished — three published
    # parameters with them, while the gate reported the contract whole. The
    # property under test is that a comment mentioning a slash-star does not
    # remove the resources under it. --verbose lists every parameter the gate
    # accounted for, and the expected one is the file's last, below the planted
    # comment.
    Control(
        gate="check-ssm-contract.py",
        path="terraform/components/kill-switch/main.tf",
        before='resource "aws_ssm_parameter" "event_bus_name" {',
        after='# reports/{platform}/manifests/* are written beside this\n'
              'resource "aws_ssm_parameter" "event_bus_name" {',
        args=["--verbose"],
        catches="a hash comment containing a slash-star erasing the resources below it",
        expect_output="kill-switch/state_machine_arn",
        expect_reject=False,
    ),
    Control(
        gate="check-ssm-contract.py",
        path="contracts/landing-zone-ssm.json",
        before='"/eks-agent-platform/{cluster}/agent-iam/guardrail_id"',
        after='"/eks-agent-platform/{cluster}/agent-iam/zzsynthetic_renamed"',
        catches="the list landing-zone's CI checks drifting from the keys this tree reads, so "
        "landing-zone looks for a key nothing reads and never for the one the operator does",
        expect_output="is not the list this tree's readers make",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="terraform/components/kill-switch/main.tf",
        # The claim becomes a plain comment rather than vanishing, so the edit
        # adds text the file did not hold and the harness can see it landed.
        before="# ssm-producer: landing-zone's agent-iam component.\n"
               'data "aws_ssm_parameter" "tenant_iam_path" {',
        after="# The IAM path the operator mints tenant roles under.\n"
              'data "aws_ssm_parameter" "tenant_iam_path" {',
        catches="a Terraform read of a key no component here writes that names no producer, "
        "which keeps the key off the list landing-zone's CI checks",
        expect_output="data.aws_ssm_parameter.tenant_iam_path",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="terraform/components/kill-switch/main.tf",
        before="# ssm-producer: landing-zone's agent-iam component.\n"
               'data "aws_ssm_parameter" "operator_role_arn" {',
        after="# ssm-producer: landing-zone's observability component.\n"
              'data "aws_ssm_parameter" "operator_role_arn" {',
        catches="two readers of one key naming different landing-zone components, so the list "
        "would send landing-zone's check to the wrong component for it",
        expect_output="its observability component",
    ),
    Control(
        gate="check-ssm-contract.py",
        path="terraform/components/cost-pipeline/main.tf",
        before="# ssm-producer: landing-zone's org-cost component.\n"
               'data "aws_ssm_parameter" "cur_export_bucket" {',
        after="# ssm-producer: landingzone's org-cost component.\n"
              'data "aws_ssm_parameter" "cur_export_bucket" {',
        catches="a producer claim naming a repository the gate does not know, here a misspelling, "
        "which would otherwise keep its key off the list without a word",
        expect_output="'landingzone'",
    ),
    # Per FEATURE, not per spelling: -n is the same absence as -A, and the table
    # listed only -A.
    Control(
        gate="check-shell-portability.py",
        path="scripts/local-kx/install.sh",
        before="set -euo pipefail",
        after="set -euo pipefail\ndeclare -n __ref=PATH",
        catches="a bash 4.3 nameref in a script that must run on the bash 3.2 macOS ships — "
        "an adjacent spelling of the absence the table already knew about",
        expect_output="declare/local -n nameref",
    ),
    # Removing a floor must make the empty-tree check fail. Without this the
    # floors it relies on could be weakened and nothing would notice — which is
    # how both of them came to be satisfiable by the gates' own directory.
    Control(
        gate="check-empty-tree.py",
        path="scripts/check-shell-portability.py",
        before="    if outside_gate_dir == 0:",
        after="    if False:",
        catches="a gate whose floor counts only what MATCHED, so a tree holding just the gate "
        "scripts satisfies it with the gates' own files and the gate certifies its own presence",
        expect_output="check-shell-portability.py",
        # It runs every other gate twice over, once clean and once mutated.
        timeout=1800,
    ),
]
def mutation_landed(original: str, mutated: str, marker: str) -> tuple[bool, str]:
    """Did the edit actually change the file's MEANING, not just its bytes?

    Three conditions, and each one has produced a false pass somewhere on this
    stack:

      changed   — a mutation that no-ops hands the gate an unmodified fixture.
                  The gate correctly passes it and the run records that pass as
                  evidence the control worked.
      present   — the edit may have applied somewhere other than intended.
      not-prior — the sharpest one. A marker the file ALREADY carried means the
                  edit landed, the bytes changed, and nothing about the meaning
                  did: planting a floor a package already meets is a mutation
                  that mutates nothing that matters.

    Reported as a reason rather than a bool so the failure names which condition
    was not met.
    """
    if mutated == original:
        return False, (
            "the mutation produced a byte-identical file, so the gate was handed an UNCHANGED "
            "fixture and its pass proves nothing — before and after are the same text"
        )
    if marker and marker not in mutated:
        return False, "the replacement text is absent after mutating; the edit described did not happen"
    if marker and marker in original:
        return False, (
            f"the marker {marker[:60]!r} was ALREADY in the file, so the edit changed bytes without "
            "changing meaning and the gate's verdict is about the original condition"
        )
    return True, ""


def harness_self_test() -> list[str]:
    """Try to fool mutation_landed. A harness nobody has attacked is one being trusted."""
    problems = []
    base = "alpha\nbeta\ngamma\n"

    ok, _ = mutation_landed(base, base, "beta")
    if ok:
        problems.append("harness: a no-op mutation was reported as landed")

    # Off-target: the file changed, but the marker claimed is not what appeared.
    ok, _ = mutation_landed(base, "alpha\nbeta\ndelta\n", "epsilon")
    if ok:
        problems.append("harness: an off-target edit was reported as landed")

    # Pre-existing: the marker was already there, so meaning did not change.
    ok, _ = mutation_landed(base, base + "extra\n", "beta")
    if ok:
        problems.append("harness: a pre-existing marker was reported as a landed mutation")

    # A DERIVED anchor has two ways to stop deciding what it edits, and both
    # have to raise rather than pick something. Silently matching nothing is the
    # vacuity a literal anchor already produced once; silently matching several
    # places is the same failure inverted — the control still runs, and what it
    # edits is chosen by whichever occurrence comes first in the file.
    def probe(anchor, text):
        c = Control(
            gate="check-controls.py", path="scripts/check-controls.py",
            anchor=anchor, rewrite=lambda m: "x",
            catches="probe", expect_output="x",
        )
        try:
            c.resolve(text)
        except ControlAnchorError as e:
            return str(e)
        return None

    if probe(r"^delta$", base) is None:
        problems.append("harness: a derived anchor matching NOTHING was resolved instead of raising")
    if probe(r"(?m)^[a-z]+$", base) is None:
        problems.append("harness: a derived anchor matching THREE places was resolved instead of raising")
    if probe(r"(?m)^beta$", base) is not None:
        problems.append("harness: a derived anchor matching exactly once failed to resolve")

    # A literal anchor quoting a value is refused, and the same text is fine as a
    # derived anchor — which is what makes the rule a redirection rather than a
    # ban on controlling those files.
    try:
        Control(gate="check-controls.py", path="scripts/check-controls.py",
                before="version: 1.2.3", after="version: 0.0.0",
                catches="probe", expect_output="x")
        problems.append("harness: a literal anchor quoting a version was accepted")
    except ValueError:
        pass
    try:
        Control(gate="check-controls.py", path="scripts/check-controls.py",
                anchor=r"(?m)^version: \d+\.\d+\.\d+$", rewrite=lambda m: "version: 0.0.0",
                catches="probe", expect_output="x")
    except ValueError:
        problems.append("harness: a derived anchor over the same line was refused")

    # Naming an edit both ways, or neither, is a control that has not said what
    # it does. Caught at construction so it cannot reach a run.
    for kwargs in (
        {"before": "a", "after": "b", "anchor": r"a", "rewrite": lambda m: "b"},
        {},
    ):
        try:
            Control(gate="check-controls.py", path="scripts/check-controls.py",
                    catches="probe", expect_output="x", **kwargs)
        except ValueError:
            continue
        problems.append(f"harness: a control declaring {sorted(kwargs) or 'no edit'} was accepted")

    ok, why = mutation_landed(base, "alpha\nbeta\ndelta\n", "delta")
    if not ok:
        problems.append(f"harness: a genuine mutation was rejected ({why})")

    # The crash rule. Every code here exits non-zero, which is how a gate says
    # REJECTED — so if any of them classifies as a verdict, this suite reports
    # guards that do not exist.
    if crash_reason(1) is not None:
        problems.append("harness: exit 1 was classified as a crash, so real rejections cannot score")
    for code in (2, 3, 126, 127, 137):
        if crash_reason(code) is None:
            problems.append(f"harness: exit {code} would score as a rejection")

    # Against a real process, not only the table: a shell asked for a binary that
    # does not exist exits 127, and that is the case eks-gitops scored as five
    # catches.
    got = subprocess.run(
        ["sh", "-c", "definitely-not-a-real-binary-xyz"], capture_output=True, text=True
    ).returncode
    if crash_reason(got) is None:
        problems.append(
            f"harness: a missing binary really exited {got}, and that code classifies as a rejection"
        )

    # A gate can exit 127 having printed NOTHING — its tool vanished, or it
    # discards its own diagnostics. Screening crashes by matching output for
    # "Traceback" or "command not found" cannot see this shape by construction,
    # and it is the one where the floor records the strictest gate in the suite.
    # Both rules are kept: the text rule catches a gate that died mid-run and
    # said so, the NUMBER catches one that said nothing.
    silent = subprocess.run(["sh", "-c", "exit 127"], capture_output=True, text=True)
    if silent.returncode != 127 or (silent.stdout + silent.stderr).strip():
        problems.append(
            f"harness: the silent-crash fixture exited {silent.returncode} and printed "
            f"{(silent.stdout + silent.stderr)!r}. It must exit 127 and print nothing — a fixture "
            "that starts printing stops testing the case it exists for."
        )
    elif crash_reason(silent.returncode) is None:
        problems.append("harness: a SILENT exit 127 classifies as a rejection")
    if "Traceback" in (silent.stdout + silent.stderr) or "not found" in (silent.stdout + silent.stderr):
        problems.append("harness: the silent fixture is not silent, so it no longer tests the text-blind case")
    return problems


def run(gate: str, args: list[str], timeout: int = 300) -> subprocess.CompletedProcess[str]:
    """Run a gate. A timeout becomes a reportable result rather than a traceback.

    A gate that never finishes has not rejected anything, and letting the
    TimeoutExpired escape loses which control was in flight — the same
    crash-instead-of-verdict shape this suite screens gates for.
    """
    try:
        return subprocess.run(
            [str(SCRIPTS / gate), *args], capture_output=True, text=True, timeout=timeout, cwd=ROOT
        )
    except subprocess.TimeoutExpired:
        return subprocess.CompletedProcess(
            args=[gate], returncode=124,
            stdout="", stderr=f"{gate}: did not finish within {timeout}s",
        )


def anti_vacuity() -> list[str]:
    """The suite may not shrink to the gates someone remembered."""
    problems = []
    on_disk = {p.name for p in SCRIPTS.glob("check-*.py")} | {p.name for p in SCRIPTS.glob("*.sh")}
    if not on_disk:
        problems.append("no gates found on disk at all — this check is measuring nothing")
    controlled = {c.gate for c in CONTROLS}

    for gate in sorted(on_disk - controlled - set(EXEMPT)):
        problems.append(
            f"{gate} ships with no positive control. A gate nobody has broken on purpose is a gate "
            "being trusted; add a Control that introduces the violation it exists to catch."
        )
    for gate in sorted(controlled - on_disk):
        problems.append(f"a control names scripts/{gate}, which does not exist")
    for gate in sorted(set(EXEMPT) - on_disk):
        problems.append(f"{gate} is listed EXEMPT but does not exist; delete the exemption")
    return problems


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--list", action="store_true", help="print each control and the violation it introduces")
    args = ap.parse_args()

    # git is asserted HERE rather than inside each gate, because it does not
    # merely run alongside them: several scope their population to the tracked
    # set, and the controls build fixture repositories. It decides what the
    # suite is meant to examine, which makes it upstream of the entire run —
    # asserting it per-gate is too late, and its absence would surface as an
    # exception naming a binary instead of naming what could not be determined.
    require_binary("git", "determine the tracked set the gates scope themselves to")

    # COMMITTED DEBRIS. A crash mid-loop used to leave a fixture mutated on disk;
    # the restore now runs in a finally, but that does not help a mutation that
    # was already staged and committed before the crash was understood. One was:
    # a workflow-level `id-token: write` planted by a control reached main's
    # branch and was caught by CI rather than here.
    #
    # So the committed form of every control target is checked against the
    # mutation that control applies, before any control runs. Knowing the failure
    # mode does not prevent it; this does.
    debris = []
    for c in CONTROLS:
        rel = c.path.relative_to(ROOT)
        head = subprocess.run(
            ["git", "show", f"HEAD:{rel}"], capture_output=True, text=True, cwd=ROOT, timeout=60
        )
        if head.returncode != 0:
            continue
        try:
            before, after = c.resolve(head.stdout)
        except ControlAnchorError:
            # The committed form does not carry what this control edits, so it
            # cannot be carrying that control's mutation either. Whether the
            # anchor is stale is the loop below's question, against the file on
            # disk; answering it twice here would report it against the wrong
            # tree.
            continue
        if after and after not in before and after in head.stdout and before not in head.stdout:
            debris.append(f"{rel}: carries the mutation from the {c.gate} control")
    if debris:
        print(
            f"\n{len(debris)} control mutation(s) are COMMITTED, not just present on disk:\n",
            file=sys.stderr,
        )
        for d in debris:
            print(f"  - {d}", file=sys.stderr)
        print(
            "\nA control's fixture is meant to exist only between the mutation and the restore. "
            "Committed, it is a real defect in the tree wearing a test's clothes, and every control "
            "over that file now measures the debris.",
            file=sys.stderr,
        )
        return 1

    # A JUDGEMENT, not an oversight, and stated as one so a reviewer can overrule
    # it rather than having to discover it: `sh` is invoked by the self-test
    # fixtures below and is NOT asserted by name. POSIX requires it, every runner
    # and developer machine this suite targets has it, and asserting it would
    # mean asserting the shell that would have to exist for the assertion itself
    # to be reportable. If `sh` is genuinely absent the fixtures raise, and that
    # is the one binary whose absence this file does not promise to name.

    failures = harness_self_test() + anti_vacuity()
    # CASES PROVEN, incremented at the END of the loop body — after the gate has
    # passed clean, the mutation has landed, the gate has rejected, and the
    # rejection has NAMED the mutation. len(CONTROLS) is a different quantity: it
    # counts controls DECLARED, and reads the same whether every one completed a
    # proof or none did.
    proven = 0
    # Every file this run touches, with the content it had BEFORE the run. A
    # crash anywhere in the loop — including in this suite's own bookkeeping —
    # otherwise leaves a mutation on disk, and the NEXT run measures the debris:
    # a gate reported as failing open when it rejects correctly on a clean tree.
    # That happened here, and git status was what settled it, so the restore is
    # no longer left to the per-control finally alone.
    touched: dict[pathlib.Path, str] = {}

    try:
      for c in CONTROLS:
          label = f"{c.gate} ← {c.path.relative_to(ROOT)}"
          if args.list:
              print(f"  {label}\n      catches: {c.catches}")

          if not c.path.is_file():
              failures.append(f"{label}: the control's target file does not exist")
              continue
          original = c.path.read_text(encoding="utf-8")
          touched.setdefault(c.path, original)
          try:
              before, after = c.resolve(original)
          except ControlAnchorError as e:
              failures.append(f"{label}: {e}")
              continue

          # CLEAN FIRST. A non-zero exit after mutating means nothing if the gate
          # was already failing.
          pre = run(c.gate, c.args, c.timeout)
          if "Traceback (most recent call last)" in (pre.stdout + pre.stderr) or "panic:" in (pre.stdout + pre.stderr):
              failures.append(
                  f"{label}: the gate CRASHED on the UNMODIFIED tree. A crash on either fixture means "
                  "the control is measuring an exception rather than a decision."
              )
              continue
          if pre.returncode != 0:
              pre_why = crash_reason(pre.returncode)
              failures.append(
                  f"{label}: the gate does not pass on the UNMODIFIED tree (exit {pre.returncode}"
                  f"{', ' + pre_why if pre_why else ''}), so its "
                  f"reaction to the mutation proves nothing.\n      {pre.stdout.strip()[:200]} {pre.stderr.strip()[:200]}"
              )
              continue

          mutated = original.replace(before, after, 1)

          # PROVE THE MUTATION LANDED. A control that silently fails to mutate
          # hands the gate an unchanged fixture, the gate correctly passes it, and
          # the run records that pass as evidence the control worked — a false
          # negative that reads exactly like a success. Verified by inspecting the
          # text, never inferred from the exit code.
          #
          # This is why the mutation is a Python string replace rather than a
          # shell one-liner: sed address ranges, in-place flags and character
          # classes differ between BSD and GNU, so the same control can mutate on
          # one machine and no-op on the other.
          landed, why = mutation_landed(original, mutated, after)
          if not landed:
              failures.append(f"{label}: {why}")
              continue

          try:
              c.path.write_text(mutated, encoding="utf-8")
              # Read back from disk rather than trusting the write.
              if c.path.read_text(encoding="utf-8") == original:
                  failures.append(f"{label}: the mutated file on disk is identical to the original")
                  c.path.write_text(original, encoding="utf-8")
                  continue
              post = run(c.gate, c.args, c.timeout)
          finally:
              c.path.write_text(original, encoding="utf-8")

          combined = post.stdout + post.stderr

          # A CRASHING gate exits non-zero, and a floor reading exit status alone
          # records that as a successful rejection — exit-code-conflates-causes
          # occurring inside the thing built to check for it. The name-the-mutation
          # assertion below catches most of it, since a traceback rarely contains
          # the planted marker, but "rarely" is not "cannot": a crash that echoes
          # the file it choked on can carry the marker along with it.
          if not c.expect_reject:
              # ACCEPT control: the mutated fixture must still pass.
              crashed = crash_reason(post.returncode)
              if crashed is not None:
                  failures.append(
                      f"{label}: the gate exited {post.returncode} ({crashed}) on a fixture it must "
                      "accept. That is not over-matching, it is a crash, and naming it as the former "
                      "sends the reader to the wrong line."
                  )
              elif post.returncode != 0:
                  failures.append(
                      f"{label}: the gate REJECTED a fixture it must accept — it over-matches.\n"
                      f"      the control introduced: {c.catches}"
                  )
              elif c.expect_output not in combined:
                  failures.append(
                      f"{label}: the gate accepted, but its output does not contain {c.expect_output!r}"
                  )
              else:
                  proven += 1
              continue

          # A non-zero exit is how a gate says REJECTED, so every other reason a
          # process exits non-zero arrives wearing the same clothes. A traceback is
          # only the visible half: exit 127 (command not found), 126 (found but not
          # executable), 3 (a precondition this repo's gates use for a missing
          # tool) and anything above 128 (killed by a signal) all exit non-zero
          # while proving nothing about the mutation. Scored as catches, they
          # report guards that do not exist — and they do it in the tool built to
          # check the other tools, where nothing else is looking.
          #
          # So the rejection code is named rather than inferred from "not zero".
          crashed = crash_reason(post.returncode)
          if crashed is not None:
              why = crashed
              failures.append(
                  f"{label}: the gate exited {post.returncode} ({why}) on the mutated fixture. That is "
                  "not a rejection — it exits non-zero and would otherwise score as a catch.\n"
                  f"      {combined.strip().splitlines()[-1][:160] if combined.strip() else '<no output>'}"
              )
          elif "Traceback (most recent call last)" in combined or "panic:" in combined:
              failures.append(
                  f"{label}: the gate CRASHED on the mutated fixture rather than rejecting it. A crash "
                  "exits non-zero and would otherwise score as a catch, so the control would report a "
                  "guard that does not exist.\n"
                  f"      {combined.strip().splitlines()[-1][:160] if combined.strip() else ''}"
              )
          elif post.returncode == 0:
              failures.append(
                  f"{label}: the gate PASSED with the violation present — it fails open.\n"
                  f"      the control introduced: {c.catches}"
              )
          elif c.expect_output not in combined:
              failures.append(
                  f"{label}: the gate rejected, but its finding does not contain {c.expect_output!r}. "
                  "The rejection alone is not the property under test."
              )
          else:
              proven += 1

    finally:
        # Runs whatever happened above, including an exception in this file.
        left = [q for q, before in touched.items() if q.read_text(encoding="utf-8") != before]
        for q in left:
            q.write_text(touched[q], encoding="utf-8")
        if left:
            print(
                f"check-controls: restored {len(left)} file(s) a failed run had left mutated: "
                + ", ".join(str(q.relative_to(ROOT)) for q in left),
                file=sys.stderr,
            )

    # TWO LAYERS, SAFE FOR DIFFERENT REASONS, and the difference is worth writing
    # down rather than calling both of them safe:
    #
    #   `proven` initialises to 0, which is the value that FAILS below. That is a
    #   GUARANTEE — a loop that never runs leaves the failing value in place, so
    #   it does not depend on anything else executing.
    #
    #   An EMPTY registry is caught by anti_vacuity() deriving membership from the
    #   gates on disk, which indicts every gate rather than certifying them. That
    #   is a second, independent check rather than an arrangement of this one, but
    #   it is a different mechanism and would not survive anti_vacuity being
    #   rewritten to read the registry's own length.
    #
    # Every control must have either proven something or failed. A control that
    # leaves the loop recording neither is a silent skip, and the summary would
    # report it as covered.
    unaccounted = len(CONTROLS) - proven - len(failures)
    if unaccounted:
        failures.append(
            f"{unaccounted} control(s) left the loop without proving or failing anything, so this "
            "run licenses nothing. The summary counts cases PROVEN; a control that records neither "
            "outcome is covered in the count and tested nowhere."
        )

    if failures:
        print(f"\n{len(failures)} control failure(s):\n", file=sys.stderr)
        for f in failures:
            print(f"  - {f}", file=sys.stderr)
        return 1

    if proven == 0:
        print(
            "check-controls: zero controls completed a proof, so this run licenses nothing.",
            file=sys.stderr,
        )
        return 1
    print(
        f"✓ {proven} positive controls PROVEN (of {len(CONTROLS)} declared): every gate passes "
        "clean and rejects its own violation"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
