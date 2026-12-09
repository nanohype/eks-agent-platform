#!/usr/bin/env python3
"""The operator image the chart names must be able to honour the chart's own contract.

WHY THIS EXISTS

`charts/operator` ships the eval WorkflowTemplate, and `operators/` ships the
reconciler that submits workflows against it. Those two are one contract in two
files: the template DECLARES the parameters a run needs, the reconciler SUPPLIES
them. They are versioned separately — the chart by `version`, the binary by
`appVersion` — so a chart can name a binary from a different generation of the
contract, and every gate here stays green while it does.

That is not hypothetical. Chart 0.6.2 shipped a WorkflowTemplate whose route
contract is three parameters:

    model-route-base-url    the gateway prefix for the wire format
    model-route             the name that goes in the request body's `model`
    model-route-api         which body to build and which response to expect

with `appVersion: "0.5.0"` still naming the image built before that change,
whose reconciler supplied a single `gateway-url` and none of the three.

Nothing failed. `check-image-refs.py` asks whether the referenced image RESOLVES,
and 0.5.0 resolves — it is published, signed and pullable. It has no way to ask
whether the image is the same GENERATION as the templates beside it.
`check-eval-workflow.py` asserts the template's pods can be admitted and its
scripts can run, both of which stay true. helm lint, kubeconform and trivy all
pass: the manifest is valid.

The runtime consequence is the worst available shape. The three parameters carry
`value: "REPLACE_BY_EVALSUITE"` defaults — required, because Argo Workflows v4+
rejects a null parameter value — so an older reconciler that never overrides them
does not crash the workflow. The run proceeds and POSTs to the literal string
`REPLACE_BY_EVALSUITE`. Every case errors, the suite scores zero, and the result
reads as "the model failed every eval" rather than "these two artifacts are from
different releases."

WHAT THIS CHECKS

    A. Every parameter the WorkflowTemplate marks REPLACE_BY_EVALSUITE — the
       sentinel that means "the reconciler fills this in per run" — is supplied
       by the reconciler AT THE COMMIT THE CHART'S appVersion NAMES, not at HEAD.
       HEAD is what a developer reads and is exactly the thing that misleads:
       the source can be perfectly correct and shipping a binary that is not.

    B. The reverse skew: every parameter that reconciler supplies is DECLARED by
       the template. Argo accepts an undeclared parameter silently, so a
       reconciler still sending `gateway-url` at a template that dropped it
       produces no error anywhere — the value simply goes nowhere.

    C. Every CRD the chart installs declares the same fields, in every version,
       as the CRD generated at that tag (operators/config/crd/bases), and the
       chart installs every CRD that tag generates. A field the binary has no Go
       struct field for is dropped on decode; a field the binary writes that the
       chart's CRD does not declare is pruned by the API server; a kind the
       binary watches and the chart does not install keeps it from starting.

       Every description under `status` is compared too. Status is what the
       binary writes, so its description is the binary's account of its own
       behaviour — the phases it moves through, the conditions and reasons it
       sets, what it waits on before publishing a field. Chart 0.7.4 is the
       case: it documents a ModelGateway that holds Ready until every Envoy pod
       carries a ready ai-gateway-extproc, with new reasons, and names operator
       0.7.1, which decodes every field the chart declares and applies none of
       that hold. Comparing fields alone passes it, and `kubectl explain` would
       then promise a gate the running operator never applies.

       Spec descriptions, defaults and validation are not compared: they change
       what the API server documents or admits, not what the binary does, and a
       documentation-only or admission-only chart bump is legitimate. A status
       description reworded with no behaviour behind it is held until the next
       operator release carries the same text — the cost of a check that cannot
       tell a rewording from a behaviour change, paid at publication rather
       than at merge.

    D. Every flag the chart's Deployment passes is one the binary at that tag
       defines. Its flag package exits on an argument it does not know, before
       the manager starts, so a chart passing a flag added after its
       appVersion's release crashloops every operator pod on install, while
       check-chart-args.py, which reads the binary built from the same tree,
       passes. A flag merges ahead of the release that defines it, as a CRD
       field does.

    E. Every field the chart's values schema lets a tenantMetricsScrapers entry
       carry is one the binary at that tag decodes. The chart renders the list
       as --tenant-metrics-scrapers, and the binary decodes it with unknown
       fields refused, so an entry setting a field added after its
       appVersion's release stops every operator pod at startup, while check
       D, which sees only that the flag is defined, passes. The fields the
       binary decodes are the json tags of MetricsScraper at the tag. The
       entry schema has to refuse every field it does not name, or a clean
       comparison of the ones it names would say nothing about the rest, so
       an open one stops the gate. Types are not compared, as C compares no
       types, so a field whose type the schema changes after its appVersion's
       release passes E while that release refuses the new form at startup.
       Change a field's type under a new name, which E then holds.

The appVersion is resolved to source through the release tag (`operator-v<X>`),
which is the only thing that builds an image — see `.github/workflows/release.yaml`.
A missing tag is a failure, not a skip: it means the chart names a version this
repo cannot account for.

TWO MODES

    default    the merge gate. A and B fail it. A C, D or E mismatch is
               reported as a HOLD and does not: the chart's CRDs are generated
               from HEAD's Go types (the crd-docs job diffs them), the chart
               passes the flags HEAD's binary defines and admits the scraper
               fields it decodes, and an operator tag can only be cut from a
               commit after its merge, so every change to a CRD field, a flag or
               a scraper field merges ahead of the release that can honour it.
               Failing the merge on C, D or E would forbid changing any of them.

    --release  the publication gate, run by the charts-oci job before it
               packages charts/operator. A, B, C, D and E all fail it, and the
               job holds the operator chart rather than publish it — so the
               chart is published only once appVersion names an operator
               release whose CRDs match the ones it installs, that defines every
               flag it passes and that decodes every field a tenantMetricsScrapers
               entry may carry.

WHAT IT DOES NOT COVER, DELIBERATELY

    Parameters marked REPLACE_BY_APPLICATIONSET are filled by eks-gitops, in
    another repo this gate cannot read. They are reported and not enforced.

    Conditional supply. `cases-inline` and `cases-manifest` are appended inside
    branches, and this counts them as supplied. Deciding whether a branch is
    reachable for a given EvalSuite is beyond static reach, and a gate that
    claimed to do it would be claiming more than it delivers.

Usage:
    scripts/check-runtime-contract.py             # merge gate: A and B fail, C, D and E hold
    scripts/check-runtime-contract.py --list      # print both sides, then check
    scripts/check-runtime-contract.py --release   # publication gate: A, B, C, D and E fail
    scripts/check-runtime-contract.py --self-test # prove C's, D's and E's comparisons can fail
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import pathlib
import sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _chart_flags import defined_flags, passed_flags
from _source_text import strip_comments
from _tooling import EXIT_CANNOT_EVALUATE, require_binary
from pathlib import Path

try:
    import yaml
except ImportError:  # pragma: no cover - environment guard
    sys.exit("PyYAML required: pip install pyyaml")

ROOT = Path(__file__).resolve().parent.parent
CHART_YAML = ROOT / "charts" / "operator" / "Chart.yaml"
WORKFLOW_TEMPLATE = ROOT / "charts" / "operator" / "files" / "eval-runtime" / "workflow-template.yaml"
RECONCILER = "operators/internal/controller/eval_reconcile.go"
CHART_CRDS = ROOT / "charts" / "operator" / "crds"
OPERATOR_CRDS = "operators/config/crd/bases"
DEPLOYMENT = ROOT / "charts" / "operator" / "templates" / "deployment.yaml"
OPERATOR_MAIN = "operators/cmd/main.go"
VALUES_SCHEMA = ROOT / "charts" / "operator" / "values.schema.json"

# Check E's two sides: the flag the chart renders networkPolicy.tenantMetricsScrapers
# into, and the Go type the operator decodes each of its entries into. The type
# is found by its declaration rather than by its file, so a release that moves
# it is still read.
SCRAPER_FLAG = "tenant-metrics-scrapers"
SCRAPER_TYPE = "MetricsScraper"

# The sentinel a parameter's default carries when the reconciler is responsible
# for it. Distinct from REPLACE_BY_APPLICATIONSET, which names a different filler
# in a different repo.
SENTINEL_RECONCILER = "REPLACE_BY_EVALSUITE"
SENTINEL_APPLICATIONSET = "REPLACE_BY_APPLICATIONSET"

# A supplied parameter is a map literal carrying BOTH "name" and "value". The
# "value" key is load-bearing: `workflowTemplateRef` is also a
# map[string]any{"name": ...} and is not a parameter. Matching on "name" alone
# reports the template ref as a thirteenth parameter that no template declares.
SUPPLIED_PARAM = re.compile(r'map\[string\]any\{"name":\s*"([a-z0-9-]+)",\s*"value":')


def run(*args: str) -> str:
    """A git command's output. One that fails stops the gate as unable to
    evaluate: it read nothing, which is not a finding about the tree."""
    proc = subprocess.run(args, cwd=ROOT, capture_output=True, text=True)
    if proc.returncode != 0:
        print(f"FAIL: `{' '.join(args)}` exited {proc.returncode}\n{proc.stderr.strip()}", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    return proc.stdout


def chart_versions() -> tuple[str, str]:
    """(version, appVersion) from the operator chart's Chart.yaml."""
    chart = yaml.safe_load(CHART_YAML.read_text())
    app_version = str(chart.get("appVersion", "")).strip()
    if not app_version:
        sys.exit(f"FAIL: {CHART_YAML.relative_to(ROOT)} declares no appVersion.")
    return str(chart.get("version", "")).strip(), app_version


def field_paths(schema: object, prefix: str = "") -> set[str]:
    """Every field path an OpenAPI v3 schema declares.

    `[]` marks a list item and `{}` a map value, so a field moving between an
    object, a list of them and a map of them reads as a different path, which
    is what it is to a decoder.
    """
    if not isinstance(schema, dict):
        return set()
    out: set[str] = set()
    for name, sub in (schema.get("properties") or {}).items():
        path = f"{prefix}.{name}" if prefix else name
        out.add(path)
        out |= field_paths(sub, path)
    out |= field_paths(schema.get("items"), prefix + "[]")
    out |= field_paths(schema.get("additionalProperties"), prefix + "{}")
    return out


def crd_fields(text: str, where: str) -> dict[str, set[str]]:
    """version name -> the field paths its schema declares, for one CRD document.

    A document that parses to no version, or to a version with no schema, is
    not a CRD with no fields: comparing it would pass everything, so it stops
    the gate instead.
    """
    try:
        doc = yaml.safe_load(text)
    except yaml.YAMLError as exc:
        print(f"FAIL: {where} is not parseable YAML:\n{exc}")
        sys.exit(EXIT_CANNOT_EVALUATE)
    versions = ((doc or {}).get("spec") or {}).get("versions") or []
    out: dict[str, set[str]] = {}
    for v in versions:
        schema = ((v or {}).get("schema") or {}).get("openAPIV3Schema")
        if not isinstance(schema, dict) or not v.get("name"):
            print(f"FAIL: {where} has a version with no name or no openAPIV3Schema; it cannot be compared.")
            sys.exit(EXIT_CANNOT_EVALUATE)
        out[v["name"]] = field_paths(schema)
    if not out:
        print(f"FAIL: parsed no versions out of {where}; an empty CRD would match any binary.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    return out


def status_descriptions(text: str) -> dict[str, dict[str, str]]:
    """version name -> {path: description} for `status` and every field under it.

    A path present on one side and not the other is compared as a missing
    description, so a status description added or removed counts as changed.
    crd_fields() has already refused a document it cannot compare, so this
    only reads what that one accepted.
    """
    doc = yaml.safe_load(text) or {}
    out: dict[str, dict[str, str]] = {}
    for v in (doc.get("spec") or {}).get("versions") or []:
        schema = (v.get("schema") or {}).get("openAPIV3Schema") or {}
        found: dict[str, str] = {}

        def walk(node: object, path: str) -> None:
            if not isinstance(node, dict):
                return
            if isinstance(node.get("description"), str):
                found[path] = node["description"]
            for name, sub in (node.get("properties") or {}).items():
                walk(sub, f"{path}.{name}")
            walk(node.get("items"), path + "[]")
            walk(node.get("additionalProperties"), path + "{}")

        walk((schema.get("properties") or {}).get("status"), "status")
        out[v["name"]] = found
    return out


def status_description_skew(
    chart: dict[str, dict[str, dict[str, str]]], binary: dict[str, dict[str, dict[str, str]]], ref: str
) -> list[str]:
    """Check C, behaviour half: status descriptions that differ from the binary's.

    Both arguments map a CRD file name to status_descriptions() of it. Kinds and
    versions only one side has are crd_skew's findings, not repeated here.
    """
    findings: list[str] = []
    for name in sorted(set(chart) & set(binary)):
        for version in sorted(set(chart[name]) & set(binary[name])):
            c, b = chart[name][version], binary[name][version]
            for path in sorted(set(c) | set(b)):
                if c.get(path) != b.get(path):
                    findings.append(
                        f"{name} {version}: the chart's CRD describes {path} differently from the operator at {ref}; "
                        "a status description documents what the binary writes, so the chart would document "
                        "behaviour that release may not have"
                    )
    return findings


def crd_skew(chart: dict[str, dict[str, set[str]]], binary: dict[str, dict[str, set[str]]], ref: str) -> list[str]:
    """Check C: the chart's CRDs against the CRDs the binary at `ref` generates.

    Both arguments map a CRD file name to crd_fields() of it.
    """
    findings: list[str] = []
    for name in sorted(set(binary) - set(chart)):
        findings.append(f"{name}: the operator at {ref} reconciles this kind, and the chart does not install its CRD")
    for name in sorted(set(chart) - set(binary)):
        findings.append(f"{name}: the chart installs this CRD, and the operator at {ref} has no such kind")
    for name in sorted(set(chart) & set(binary)):
        for version in sorted(set(binary[name]) - set(chart[name])):
            findings.append(f"{name}: the operator at {ref} serves {version}, which the chart's CRD does not")
        for version in sorted(set(chart[name]) - set(binary[name])):
            findings.append(f"{name}: the chart's CRD serves {version}, which the operator at {ref} does not")
        for version in sorted(set(chart[name]) & set(binary[name])):
            for path in sorted(chart[name][version] - binary[name][version]):
                findings.append(f"{name} {version}: the chart's CRD declares {path}, which the operator at {ref} does not decode")
            for path in sorted(binary[name][version] - chart[name][version]):
                findings.append(f"{name} {version}: the operator at {ref} declares {path}, which the chart's CRD prunes")
    return findings


def chart_crd_texts() -> dict[str, tuple[str, str]]:
    """CRD file name -> (text, where) for every CRD the chart installs."""
    files = sorted(CHART_CRDS.glob("*.yaml"))
    if not files:
        print(f"FAIL: no CRDs under {CHART_CRDS.relative_to(ROOT)}; check C would compare nothing.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    return {f.name: (f.read_text(), str(f.relative_to(ROOT))) for f in files}


def binary_crd_texts(ref: str) -> dict[str, tuple[str, str]]:
    """CRD file name -> (text, where) for every CRD generated at `ref`."""
    names = [
        line.rsplit("/", 1)[-1]
        for line in run("git", "ls-tree", "--name-only", f"{ref}:{OPERATOR_CRDS}").split()
        if line.endswith(".yaml")
    ]
    if not names:
        print(f"FAIL: no CRDs under {OPERATOR_CRDS} at {ref}; check C would compare nothing.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    return {n: (run("git", "show", f"{ref}:{OPERATOR_CRDS}/{n}"), f"{OPERATOR_CRDS}/{n} at {ref}") for n in names}


def crd_contract_skew(chart: dict[str, tuple[str, str]], binary: dict[str, tuple[str, str]], ref: str) -> list[str]:
    """Check C in full: the fields both sides decode, then the status both describe."""
    chart_fields = {n: crd_fields(t, w) for n, (t, w) in chart.items()}
    binary_fields = {n: crd_fields(t, w) for n, (t, w) in binary.items()}
    return crd_skew(chart_fields, binary_fields, ref) + status_description_skew(
        {n: status_descriptions(t) for n, (t, _) in chart.items()},
        {n: status_descriptions(t) for n, (t, _) in binary.items()},
        ref,
    )


def flag_contract_skew(deployment: str, main_go: str, ref: str) -> list[str]:
    """Check D: every flag the chart's Deployment passes is one the binary at `ref` defines.

    Either side parsing to nothing stops the gate rather than passing it: an
    empty set on either side makes the comparison true whatever the chart passes.
    """
    passed = passed_flags(deployment)
    if not passed:
        print(f"FAIL: parsed no flags out of {DEPLOYMENT.relative_to(ROOT)}'s container args; check D would compare nothing.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    defined = defined_flags(main_go)
    if not defined:
        print(f"FAIL: parsed no flag definitions out of {OPERATOR_MAIN} at {ref}; check D would compare nothing.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    return [
        f"the chart passes --{name}, which the operator at {ref} does not define: its flag package exits "
        "on an argument it does not know, so every operator pod would crashloop at startup"
        for name in passed
        if name not in defined
    ]


def _resolve(doc: dict, node: object, where: str) -> object:
    """`node`, or the definition its `$ref` names, followed until it names none.

    Keywords beside a `$ref` are not read: they apply alongside the definition
    it names, so they can only narrow what it admits, never widen it.
    """
    seen: set[str] = set()
    while isinstance(node, dict) and "$ref" in node:
        ref = node["$ref"]
        if not isinstance(ref, str) or not ref.startswith("#/") or ref in seen:
            print(f"FAIL: {where} has a $ref this check cannot follow ({ref!r}); "
                  "check E cannot read what a tenantMetricsScrapers entry may carry.")
            sys.exit(EXIT_CANNOT_EVALUATE)
        seen.add(ref)
        node = doc
        for part in ref[2:].split("/"):
            node = node.get(part.replace("~1", "/").replace("~0", "~")) if isinstance(node, dict) else None
    return node


def scraper_entry_fields(schema_text: str, where: str) -> list[str]:
    """Check E, chart half: every field the values schema lets a tenantMetricsScrapers entry carry.

    An entry schema that does not refuse the fields it leaves unnamed stops the
    gate: what it names is then not all it admits, and a comparison of what it
    names would pass whatever else the chart renders into the flag.
    """
    try:
        doc = json.loads(schema_text)
    except json.JSONDecodeError as exc:
        print(f"FAIL: {where} is not parseable JSON:\n{exc}")
        sys.exit(EXIT_CANNOT_EVALUATE)
    node: object = doc
    for key in ("properties", "networkPolicy", "properties", "tenantMetricsScrapers", "items"):
        node = _resolve(doc, node, where)
        node = node.get(key) if isinstance(node, dict) else None
    entry = _resolve(doc, node, where)
    fields = sorted(entry.get("properties") or {}) if isinstance(entry, dict) else []
    if not fields:
        print(f"FAIL: parsed no tenantMetricsScrapers entry fields out of {where}; check E would compare nothing.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    if entry.get("additionalProperties") is not False or entry.get("patternProperties"):
        print(f"FAIL: {where} lets a tenantMetricsScrapers entry carry fields it does not name, so check E "
              "cannot list what the chart renders into the flag. Refuse the rest with additionalProperties: "
              "false and no patternProperties.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    return fields


# One field of a struct, as gofmt writes it: its name, its type, then its tag.
# An embedded field has no name before its type, so it does not match, and the
# reader stops on it rather than guess which fields it promotes.
GO_FIELD = re.compile(r"^\s*(?P<name>[A-Za-z_]\w*)\s+(?P<type>[^\s`][^`]*?)\s*(?:`(?P<tag>[^`]*)`)?\s*$")
JSON_TAG = re.compile(r'(?:^|\s)json:"(?P<value>[^"]*)"')


def decoded_fields(go_source: str, where: str) -> set[str]:
    """Check E, binary half: the JSON names encoding/json decodes into MetricsScraper.

    Read from the json tags, as code, so a field inside a comment decodes
    nothing. A field whose name is not in a json tag stops the gate rather than
    being guessed at: an embedded type promotes fields this does not read, and
    an untagged field is matched by its Go name, case-insensitively, which this
    does not model. An unexported field, or one tagged "-", is never set.
    """
    code = strip_comments(go_source, "go")
    body = re.search(rf"^type\s+{SCRAPER_TYPE}\s+struct\s*\{{(.*?)^\}}", code, re.M | re.S)
    if not body:
        print(f"FAIL: found no `type {SCRAPER_TYPE} struct` in {where}; check E would compare nothing.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    names: set[str] = set()
    for line in body.group(1).splitlines():
        if not line.strip():
            continue
        field = GO_FIELD.match(line)
        if field and not field.group("name")[0].isupper():
            continue
        tag = JSON_TAG.search(field.group("tag") or "") if field else None
        name = tag.group("value").split(",")[0] if tag else ""
        if not name:
            print(f"FAIL: {where} declares {SCRAPER_TYPE} with a field whose JSON name is not in a json tag "
                  f"({line.strip()!r}); check E cannot tell what it decodes.")
            sys.exit(EXIT_CANNOT_EVALUATE)
        if tag.group("value") != "-":
            names.add(name)
    if not names:
        print(f"FAIL: parsed no decoded fields out of {SCRAPER_TYPE} in {where}; check E would compare nothing.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    return names


def scraper_type_source(ref: str) -> tuple[str, str]:
    """(source, where) of the one file that declares MetricsScraper at `ref`, tests aside."""
    proc = subprocess.run(
        ["git", "grep", "-l", "-E", rf"^type {SCRAPER_TYPE} struct", ref, "--", "operators/", ":(exclude)*_test.go"],
        cwd=ROOT, capture_output=True, text=True,
    )
    if proc.returncode not in (0, 1):
        print(f"FAIL: `git grep` for {SCRAPER_TYPE} at {ref} exited {proc.returncode}\n{proc.stderr.strip()}",
              file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    files = proc.stdout.split()
    if len(files) != 1:
        print(f"FAIL: the operator at {ref} defines --{SCRAPER_FLAG}, and {len(files)} file(s) declare "
              f"{SCRAPER_TYPE} there ({', '.join(files) or 'none'}); check E cannot tell what it decodes.")
        sys.exit(EXIT_CANNOT_EVALUATE)
    return run("git", "show", files[0]), f"{files[0].split(':', 1)[1]} at {ref}"


def scraper_field_skew(schema: tuple[str, str], scraper_type: tuple[str, str] | None, ref: str) -> list[str]:
    """Check E: every field a tenantMetricsScrapers entry may carry is one the binary at `ref` decodes.

    `schema` and `scraper_type` are (text, where). `scraper_type` is None when
    that release defines no --tenant-metrics-scrapers: the schema is still read,
    so an open one stops the gate whatever appVersion names, and the flag
    itself is check D's to report.
    """
    admitted = scraper_entry_fields(*schema)
    if scraper_type is None:
        return []
    decoded = decoded_fields(*scraper_type)
    return [
        f"the chart lets a tenantMetricsScrapers entry carry {name}, which {SCRAPER_TYPE} at {ref} has no "
        "field for: that release refuses a field it does not decode, so an entry setting it stops every "
        "operator pod at startup"
        for name in admitted
        if name not in decoded
    ]


def publication_skew(
    chart_crds: dict[str, tuple[str, str]],
    binary_crds: dict[str, tuple[str, str]],
    deployment: str,
    binary_main: str,
    schema: tuple[str, str],
    scraper_type_at,
    ref: str,
) -> list[str]:
    """Checks C, D and E together: every finding that holds the chart's publication.

    `scraper_type_at(ref)` returns (source, where) of MetricsScraper at `ref`,
    and is asked only when that release defines --tenant-metrics-scrapers.
    """
    scraper_type = scraper_type_at(ref) if SCRAPER_FLAG in defined_flags(binary_main) else None
    return (
        crd_contract_skew(chart_crds, binary_crds, ref)
        + flag_contract_skew(deployment, binary_main, ref)
        + scraper_field_skew(schema, scraper_type, ref)
    )


def declared_parameters() -> dict[str, str | None]:
    """Parameter name -> default value, from the template's arguments.parameters."""
    try:
        doc = yaml.safe_load(WORKFLOW_TEMPLATE.read_text())
    except yaml.YAMLError as exc:
        sys.exit(
            f"FAIL: {WORKFLOW_TEMPLATE.relative_to(ROOT)} is not parseable YAML, so the "
            f"contract it declares cannot be read:\n{exc}"
        )
    params = (doc or {}).get("spec", {}).get("arguments", {}).get("parameters")
    if not params:
        sys.exit(
            f"FAIL: parsed no parameters out of {WORKFLOW_TEMPLATE.relative_to(ROOT)}.\n"
            "       An empty parse satisfies every comparison below, so it fails here "
            "instead of passing vacuously."
        )
    return {p["name"]: p.get("value") for p in params if isinstance(p, dict) and "name" in p}


def supplied_parameters(ref: str) -> set[str]:
    """Parameter names the reconciler supplies, read at a git ref rather than at HEAD."""
    source = run("git", "show", f"{ref}:{RECONCILER}")
    supplied = set(SUPPLIED_PARAM.findall(source))
    if not supplied:
        sys.exit(
            f"FAIL: parsed no supplied parameters out of {RECONCILER} at {ref}.\n"
            "       Either the construction changed shape or SUPPLIED_PARAM stopped "
            "matching it. An empty set would pass check A silently, so it fails here."
        )
    return supplied


def main(listing: bool, release: bool) -> int:
    require_binary("git", "read the committed tree this compares the runtime contract against")

    chart_version, app_version = chart_versions()
    tag = f"operator-v{app_version}"

    tags = run("git", "tag", "--list", tag).split()
    if tag not in tags:
        print(f"FAIL: chart appVersion {app_version} names release tag {tag}, which does not exist.")
        print("      Only a tag builds an operator image (.github/workflows/release.yaml), so an")
        print("      appVersion with no tag behind it names an image nothing ever built.")
        print("      If the tag exists upstream, this checkout is missing it — fetch-depth: 0.")
        return 1

    commit = run("git", "rev-parse", "--short", f"{tag}^{{commit}}").strip()
    declared = declared_parameters()
    supplied = supplied_parameters(tag)

    reconciler_owned = {n for n, v in declared.items() if v == SENTINEL_RECONCILER}
    appset_owned = {n for n, v in declared.items() if v == SENTINEL_APPLICATIONSET}

    if not reconciler_owned:
        print(f"FAIL: no declared parameter carries the {SENTINEL_RECONCILER} sentinel.")
        print("      Check A compares against that set, so an empty one makes this gate assert")
        print("      nothing while reporting success. Either the contract changed shape or the")
        print("      sentinel was renamed; both need a human.")
        return 1

    if listing:
        print(f"chart appVersion : {app_version}  ->  {tag} ({commit})")
        print(f"declared by template ({len(declared)}):")
        for name in sorted(declared):
            owner = {
                SENTINEL_RECONCILER: "reconciler",
                SENTINEL_APPLICATIONSET: "applicationset",
            }.get(declared[name], "default")
            print(f"  {name:<24} [{owner}]")
        print(f"supplied by reconciler at {tag} ({len(supplied)}):")
        for name in sorted(supplied):
            print(f"  {name}")
        print()

    failures: list[str] = []

    # A. every reconciler-owned parameter is actually supplied by that binary
    missing = sorted(reconciler_owned - supplied)
    for name in missing:
        failures.append(
            f"template requires '{name}' from the reconciler, but the binary at {tag} "
            f"({commit}) never supplies it — a run gets the literal "
            f"'{SENTINEL_RECONCILER}'"
        )

    # B. every supplied parameter is declared; Argo drops undeclared ones in silence
    undeclared = sorted(supplied - set(declared))
    for name in undeclared:
        failures.append(
            f"reconciler at {tag} ({commit}) supplies '{name}', which the template does not "
            f"declare — Argo accepts it and discards it"
        )

    if appset_owned:
        print(
            f"note: {len(appset_owned)} parameter(s) filled by eks-gitops, not enforced here: "
            + ", ".join(sorted(appset_owned))
        )

    # C, D and E: the binary's CRDs decode the same fields as the chart's and
    # describe the same status, it defines every flag the chart passes it, and
    # it decodes every field the chart lets a scraper entry carry.
    deployment = DEPLOYMENT.read_text(encoding="utf-8")
    binary_main = run("git", "show", f"{tag}:{OPERATOR_MAIN}")
    schema = (VALUES_SCHEMA.read_text(encoding="utf-8"), str(VALUES_SCHEMA.relative_to(ROOT)))
    skew = publication_skew(chart_crd_texts(), binary_crd_texts(tag), deployment, binary_main, schema,
                            scraper_type_source, tag)
    passed = passed_flags(deployment) or []
    defined = defined_flags(binary_main)
    compared = SCRAPER_FLAG in defined
    if listing:
        print(f"flags the chart passes, against {tag} ({len(passed)}):")
        for name in passed:
            print(f"  --{name:<30} {'defined' if name in defined else 'NOT DEFINED'}")
        print()
        admitted = scraper_entry_fields(*schema)
        if not compared:
            print(f"fields a tenantMetricsScrapers entry may carry ({len(admitted)}): not compared, since "
                  f"{tag} defines no --{SCRAPER_FLAG}")
        else:
            scraper_type = scraper_type_source(tag)
            decoded = decoded_fields(*scraper_type)
            print(f"fields a tenantMetricsScrapers entry may carry, against {SCRAPER_TYPE} in "
                  f"{scraper_type[1]} ({len(admitted)}):")
            for name in admitted:
                print(f"  {name:<32} {'decoded' if name in decoded else 'NOT DECODED'}")
        print()
    if release:
        failures.extend(skew)

    if failures:
        print(f"\nFAIL: chart {CHART_YAML.relative_to(ROOT)} and the image it names are different")
        print("      generations of the same contract.\n")
        for f in failures:
            print(f"  - {f}")
        print(
            "\n  Fix: publish an operator image from a commit that honours the current chart"
            "\n  (tag operator-v<next>), then point appVersion at it."
        )
        return 1

    if skew:
        print(f"\nHOLD: chart {chart_version} cannot be published while appVersion names {app_version} ({commit}):\n")
        for f in skew:
            print(f"  - {f}")
        print(
            "\n  This does not fail the merge. The charts-oci release job runs this gate with"
            "\n  --release and holds the operator chart until appVersion names an operator release"
            "\n  whose CRDs match the chart's, that defines every flag the chart passes and that"
            "\n  decodes every field a tenantMetricsScrapers entry may carry: tag operator-v<next>"
            "\n  from a commit carrying them, then point appVersion at it.\n"
        )

    print(
        f"Runtime contract OK{' for the merge' if skew else ''}: chart names operator {app_version} ({commit}); "
        f"it supplies all {len(reconciler_owned)} reconciler-owned parameter(s) and "
        f"declares all {len(supplied)} it sends"
        + ("; publication is held above." if skew
           else ", its CRDs decode every field the chart's declare and describe the same status, "
                f"it defines all {len(passed)} flag(s) the chart passes"
                + (f", and its {SCRAPER_TYPE} decodes every field a tenantMetricsScrapers entry may carry."
                   if compared else "."))
    )
    return 0


def self_test() -> int:
    """Checks C, D and E against synthetic inputs: each skew they must report, and each change they must not."""

    def crd(*fields: str, version: str = "v1alpha1", description: str = "", pattern: str = "",
            described: str = "") -> str:
        """`description` goes on every leaf whose path starts with `described`."""
        props = {}
        for f in fields:
            node = props
            parts = f.split(".")
            for part in parts[:-1]:
                node = node.setdefault(part, {"type": "object", "properties": {}})["properties"]
            leaf = {"type": "string"}
            if description and f.startswith(described):
                leaf["description"] = description
            if pattern:
                leaf["pattern"] = pattern
            node.setdefault(parts[-1], leaf)
        schema = {"type": "object", "properties": props}
        return yaml.safe_dump({"spec": {"versions": [{"name": version, "schema": {"openAPIV3Schema": schema}}]}})

    def spec_doc(spec_properties: dict) -> str:
        schema = {"type": "object", "properties": {"spec": {"type": "object", "properties": spec_properties}}}
        return yaml.safe_dump({"spec": {"versions": [{"name": "v1alpha1", "schema": {"openAPIV3Schema": schema}}]}})

    def agents(*fields: str) -> str:
        return spec_doc({"agents": {"type": "array", "items": {
            "type": "object", "properties": {f: {"type": "string"} for f in fields}}}})

    def selectors(*fields: str) -> str:
        return spec_doc({"selectors": {"type": "object", "additionalProperties": {
            "type": "object", "properties": {f: {"type": "string"} for f in fields}}}})

    def conditions(reason_description: str) -> str:
        reason = {"type": "string", "description": reason_description}
        status = {"type": "object", "properties": {"conditions": {
            "type": "array", "items": {"type": "object", "properties": {"reason": reason}}}}}
        schema = {"type": "object", "properties": {"status": status}}
        return yaml.safe_dump({"spec": {"versions": [{"name": "v1alpha1", "schema": {"openAPIV3Schema": schema}}]}})

    base = crd("spec.tenant", "status.phase")
    cases: list[tuple[str, dict[str, str], dict[str, str], str | None]] = [
        ("identical CRDs", {"p.yaml": base}, {"p.yaml": base}, None),
        ("spec description changed", {"p.yaml": crd("spec.tenant", "status.phase", description="reworded", described="spec.")},
         {"p.yaml": base}, None),
        ("status description added", {"p.yaml": crd("spec.tenant", "status.phase", description="waits on pods", described="status.")},
         {"p.yaml": base}, "describes status.phase differently"),
        ("status description changed",
         {"p.yaml": crd("spec.tenant", "status.phase", description="waits on pods", described="status.")},
         {"p.yaml": crd("spec.tenant", "status.phase", description="waits on Programmed", described="status.")},
         "describes status.phase differently"),
        ("status description of a list item changed",
         {"p.yaml": conditions("NoReadyEnvoyPod or ExtProcNotInjected")},
         {"p.yaml": conditions("GatewayNotProgrammed")},
         "describes status.conditions[].reason differently"),
        ("validation changed", {"p.yaml": crd("spec.tenant", "status.phase", pattern="^[a-z]+$")}, {"p.yaml": base}, None),
        ("chart declares a field the binary lacks", {"p.yaml": crd("spec.tenant", "status.phase", "status.evalRoleArn")},
         {"p.yaml": base}, "declares status.evalRoleArn"),
        ("binary declares a field the chart prunes", {"p.yaml": base},
         {"p.yaml": crd("spec.tenant", "status.phase", "status.evalRoleArn")}, "status.evalRoleArn, which the chart's CRD prunes"),
        ("binary reconciles a kind the chart does not install", {"p.yaml": base},
         {"p.yaml": base, "q.yaml": base}, "q.yaml: the operator at"),
        ("chart installs a kind the binary does not reconcile", {"p.yaml": base, "q.yaml": base},
         {"p.yaml": base}, "q.yaml: the chart installs this CRD"),
        ("chart serves a version the binary does not", {"p.yaml": crd("spec.tenant", "status.phase", version="v1beta1")},
         {"p.yaml": base}, "the chart's CRD serves v1beta1"),
        ("binary serves a version the chart does not", {"p.yaml": base},
         {"p.yaml": crd("spec.tenant", "status.phase", version="v1beta1")}, "operator-vX serves v1beta1"),
        ("a list item gains a field", {"p.yaml": agents("name", "route")}, {"p.yaml": agents("name")},
         "declares spec.agents[].route"),
        ("a map value gains a field", {"p.yaml": selectors("key", "operator")}, {"p.yaml": selectors("key")},
         "declares spec.selectors{}.operator"),
    ]
    def texts(docs: dict[str, str]) -> dict[str, tuple[str, str]]:
        return {n: (t, f"self-test {n}") for n, t in docs.items()}

    def deployment(*args: str, comment: str = "", env: str = "") -> str:
        """A Deployment whose manager container passes `args`, with `comment` above it and `env` after."""
        return (
            f"{comment}\nspec:\n  template:\n    spec:\n      containers:\n        - name: manager\n          args:\n"
            + "".join(f"            - {a}\n" for a in args)
            + "          env:\n"
            + (f"            - name: HINT\n              value: {env}\n" if env else "            []\n")
        )

    def main_go(*flags: str, commented: str = "", raw: str = "") -> str:
        """A main.go registering `flags`, `commented` inside a comment, and `raw` as written."""
        body = "".join(f'\tflag.StringVar(&v, "{f}", "", "")\n' for f in flags)
        if commented:
            body += f'\t// flag.StringVar(&v, "{commented}", "", "")\n'
        if raw:
            body += f"\t{raw}\n"
        return f"package main\n\nfunc main() {{\n{body}}}\n"

    flag_cases: list[tuple[str, str, str, str | None]] = [
        ("the binary defines every flag the chart passes", deployment("--a=1", "--b=2"), main_go("a", "b"), None),
        ("the binary defines a flag the chart does not pass", deployment("--a=1"), main_go("a", "b"), None),
        ("a flag named in a comment outside args is not passed",
         deployment("--a=1", comment="# --b is documented here, not passed"), main_go("a"), None),
        ("a flag named outside the args block is not passed",
         deployment("--a=1", env='"--b"'), main_go("a"), None),
        ("the chart passes a flag the binary lacks", deployment("--a=1", "--b=2"), main_go("a"),
         "passes --b, which the operator at operator-vX does not define"),
        ("a flag quoted whole is still passed",
         deployment("--a=1", '{{ printf "--b=%s" (toJson .Values.b) | quote }}'), main_go("a"), "passes --b"),
        ("a definition inside a comment defines nothing", deployment("--a=1", "--b=2"), main_go("a", commented="b"),
         "passes --b"),
        ("a flag registered with flag.Var, flag.String or flag.Func is defined",
         deployment("--a=1", "--b=2", "--c=3"),
         main_go(raw='flag.Var(&v, "a", "")\n\tflag.String("b", "", "")\n\tflag.Func("c", "", fn)'), None),
        ("a flag passed with one dash is still passed", deployment("--a=1", "-b=2"), main_go("a"), "passes --b"),
        ("a flag a library registers is not read, and fails closed",
         deployment("--a=1", "--zap-log-level=info"), main_go("a", raw="opts.BindFlags(flag.CommandLine)"),
         "passes --zap-log-level"),
    ]

    def values_schema(*fields: str, entry_extra: dict | None = None, via_ref: bool = True) -> tuple[str, str]:
        """A values schema whose tenantMetricsScrapers entries name `fields` and refuse the rest.

        `entry_extra` is merged into the entry schema; `via_ref` reaches the
        list through $defs, as the chart's own schema does.
        """
        entry = {"type": "object", "additionalProperties": False,
                 "properties": {f: {"type": "string"} for f in fields}, **(entry_extra or {})}
        scrapers = {"type": "array", "items": entry}
        doc: dict = {"properties": {"networkPolicy": {"properties": {}}}}
        if via_ref:
            doc["$defs"] = {"tenantMetricsScrapers": scrapers, "networkPolicy": doc.pop("properties")["networkPolicy"]}
            doc["$defs"]["networkPolicy"]["properties"]["tenantMetricsScrapers"] = {"$ref": "#/$defs/tenantMetricsScrapers"}
            doc["properties"] = {"networkPolicy": {"$ref": "#/$defs/networkPolicy"}}
        else:
            doc["properties"]["networkPolicy"]["properties"]["tenantMetricsScrapers"] = scrapers
        return json.dumps(doc), "self-test values.schema.json"

    def scraper_go(*fields: str, prelude: str = "") -> tuple[str, str]:
        """A Go file declaring MetricsScraper with `fields` as written, after `prelude`."""
        body = "".join(f"\t{f}\n" for f in fields)
        return f"package controller\n\n{prelude}type {SCRAPER_TYPE} struct {{\n{body}}}\n", "self-test metrics_scrapers.go"

    namespace = 'Namespace string `json:"namespace"`'
    pod_labels = 'PodLabels map[string]string `json:"podLabels,omitempty"`'
    ports = 'Ports []intstr.IntOrString `json:"ports,omitempty"`'
    scraper_cases: list[tuple[str, tuple[str, str], tuple[str, str] | None, str | None]] = [
        ("the binary decodes every field an entry may carry",
         values_schema("namespace", "podLabels", "ports"), scraper_go(namespace, pod_labels, ports), None),
        ("the binary decodes a field the chart does not admit",
         values_schema("namespace"), scraper_go(namespace, pod_labels), None),
        ("the chart admits a field the binary lacks",
         values_schema("namespace", "podLabels", "ports"), scraper_go(namespace, pod_labels),
         "carry ports, which MetricsScraper at operator-vX has no field for"),
        ("the chart admits a field the binary lacks, with no $ref on the way",
         values_schema("namespace", "ports", via_ref=False), scraper_go(namespace), "carry ports"),
        ("a field tagged \"-\" is never decoded",
         values_schema("namespace", "ports"), scraper_go(namespace, 'Ports []int32 `json:"-"`'), "carry ports"),
        ("an unexported field is never decoded",
         values_schema("namespace", "ports"), scraper_go(namespace, 'ports []int32 `json:"ports"`'), "carry ports"),
        ("a field inside a comment decodes nothing",
         values_schema("namespace", "ports"), scraper_go(namespace, '// Ports []int32 `json:"ports"`'), "carry ports"),
        ("another type's field is not MetricsScraper's",
         values_schema("namespace", "ports"),
         scraper_go(namespace, prelude='type other struct {\n\tPorts []int32 `json:"ports"`\n}\n\n'), "carry ports"),
        ("a release defining no --tenant-metrics-scrapers leaves the flag to check D",
         values_schema("namespace", "ports"), None, None),
    ]

    failures: list[str] = []
    results = [(label, crd_contract_skew(texts(chart), texts(binary), "operator-vX"), want)
               for label, chart, binary, want in cases]
    results += [(label, flag_contract_skew(chart, binary, "operator-vX"), want)
                for label, chart, binary, want in flag_cases]
    results += [(label, scraper_field_skew(schema, source, "operator-vX"), want)
                for label, schema, source, want in scraper_cases]

    # The three checks as main() runs them, so dropping one from the verdict
    # fails here rather than only under --release against a real tag.
    def never_asked(ref: str) -> tuple[str, str]:
        raise AssertionError(f"MetricsScraper was read at {ref}, which defines no --{SCRAPER_FLAG}")

    same_crds = texts({"p.yaml": base})
    results += [
        ("the publication skew carries a scraper field the binary lacks",
         publication_skew(same_crds, same_crds, deployment(f"--{SCRAPER_FLAG}=x"), main_go(SCRAPER_FLAG),
                          values_schema("namespace", "ports"), lambda ref: scraper_go(namespace), "operator-vX"),
         "carry ports, which MetricsScraper at operator-vX has no field for"),
        ("the publication skew carries a flag the binary lacks",
         publication_skew(same_crds, same_crds, deployment("--a=1", "--b=2"), main_go("a"),
                          values_schema("namespace"), never_asked, "operator-vX"),
         "passes --b, which the operator at operator-vX does not define"),
        ("the publication skew carries a CRD field the binary lacks",
         publication_skew(texts({"p.yaml": crd("spec.tenant", "status.phase", "status.evalRoleArn")}), same_crds,
                          deployment("--a=1"), main_go("a"), values_schema("namespace"), never_asked, "operator-vX"),
         "declares status.evalRoleArn"),
        ("the publication skew asks no type of a release without the flag, and is clean",
         publication_skew(same_crds, same_crds, deployment("--a=1"), main_go("a"),
                          values_schema("namespace", "ports"), never_asked, "operator-vX"),
         None),
    ]
    stops = 0
    # Either side parsing to nothing stops the gate as unable to evaluate, never
    # a pass: an empty set on either side makes the comparison true whatever the
    # chart passes. So does an entry schema admitting fields it does not name,
    # and a field whose JSON name the reader would have to guess.
    for label, attempt in [
        ("an args block naming no flag", lambda: flag_contract_skew(deployment(), main_go("a"), "operator-vX")),
        ("a main.go defining no flag", lambda: flag_contract_skew(deployment("--a=1"), main_go(), "operator-vX")),
        ("an entry schema naming no field",
         lambda: scraper_field_skew(values_schema(), scraper_go(namespace), "operator-vX")),
        ("an entry schema admitting fields it does not name",
         lambda: scraper_field_skew(values_schema("namespace", entry_extra={"additionalProperties": True}),
                                    scraper_go(namespace), "operator-vX")),
        ("an entry schema admitting fields by pattern",
         lambda: scraper_field_skew(values_schema("namespace", entry_extra={"patternProperties": {"^x-": {}}}),
                                    scraper_go(namespace), "operator-vX")),
        ("an open entry schema, whatever release appVersion names",
         lambda: scraper_field_skew(values_schema("namespace", entry_extra={"additionalProperties": True}),
                                    None, "operator-vX")),
        ("a $ref outside the schema",
         lambda: scraper_field_skew(("{\"properties\": {\"networkPolicy\": {\"$ref\": \"other.json#/np\"}}}",
                                     "self-test values.schema.json"), scraper_go(namespace), "operator-vX")),
        ("a source declaring no MetricsScraper",
         lambda: scraper_field_skew(values_schema("namespace"),
                                    ("package controller\n", "self-test metrics_scrapers.go"), "operator-vX")),
        ("an untagged field",
         lambda: scraper_field_skew(values_schema("namespace"), scraper_go("Namespace string"), "operator-vX")),
        ("a MetricsScraper whose every field is tagged \"-\", which decodes nothing",
         lambda: scraper_field_skew(values_schema("namespace"), scraper_go('Namespace string `json:"-"`'),
                                    "operator-vX")),
        ("an embedded field",
         lambda: scraper_field_skew(values_schema("namespace"), scraper_go(namespace, "Selector"), "operator-vX")),
    ]:
        try:
            attempt()
        except SystemExit as stopped:
            ok = stopped.code == EXIT_CANNOT_EVALUATE
            outcome = f"stopped with exit {stopped.code}"
        else:
            ok, outcome = False, "compared, and passed"
        stops += 1
        print(f"  {'ok  ' if ok else 'BAD '}{label} -> {outcome}")
        if not ok:
            failures.append(f"{label}: expected the gate to stop with exit {EXIT_CANNOT_EVALUATE}, got: {outcome}")

    for label, found, want in results:
        if want is None:
            ok = not found
        else:
            ok = any(want in f for f in found)
        print(f"  {'ok  ' if ok else 'BAD '}{label} -> {'reported: ' + '; '.join(found) if found else 'clean'}")
        if not ok:
            failures.append(f"{label}: expected {'clean' if want is None else repr(want)}, got {found or 'clean'}")
    if failures:
        print(f"\nFAIL  self-test: {len(failures)} case(s) behaved wrongly")
        for f in failures:
            print(f"  - {f}")
        return 1
    greens = sum(1 for _, _, want in results if want is None)
    print(f"\nOK    self-test: all {len(results) + stops} cases behaved as specified ({greens} of them must stay clean, "
          f"and did, and {stops} must stop the gate, and did).")
    return 0



# Argument parsing is strict on purpose: a gate that ignores argv cannot tell a
# renamed flag from a correct one, so a CI step naming a mode this script does
# not have would keep exiting 0. scripts/check-gates.py asserts this for every
# gate here.
def _parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument('--list', action='store_true', help='print every contract term checked, not only the failures')
    ap.add_argument('--release', action='store_true', help='fail on CRD, flag and scraper-field skew too, as the charts-oci publication gate does')
    ap.add_argument('--self-test', action='store_true', help="prove the CRD, flag and scraper-field comparisons report skew and ignore what they should")
    return ap.parse_args()


if __name__ == "__main__":
    args = _parse_args()
    if args.self_test:
        sys.exit(self_test())
    sys.exit(main(listing=args.list, release=args.release))
