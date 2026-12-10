#!/usr/bin/env python3
"""Every SSM parameter this repo publishes must have a consumer, and every
parameter it consumes must have a producer.

An SSM parameter is a contract between two things that never reference each
other. Nothing links them: the writer applies, the reader reads a string, and if
the two disagree — or if the reader was never built — both sides are green and
the feature is simply absent. The operator makes this worse in the direction
that matters, deliberately: it sweeps its whole subtree with
GetParametersByPath and ignores keys it does not recognise, so adding an output
is non-breaking. The cost is that publishing an output nobody reads is also
non-breaking, and looks identical.

That is not hypothetical. A component in this tree published a JSON catalog of
accelerator node pools, keyed for a CRD the operator does not define, alongside
two IAM role ARNs for consumers bound by EKS Pod Identity — which never need an
ARN. Three parameters read by nothing, indistinguishable from a working contract
for as long as anyone looked. The component has since been deleted along with
the addons it served; this check is what makes the next one visible.

So a published parameter has to name its consumer, and this checks that each one
does. A parameter is consumed when any of these holds:

  1. Some component in this repo reads it with `data "aws_ssm_parameter"`.
  2. It sits under /eks-agent-platform/<cluster>/, its relative key appears in
     the operator's Config.assign switch, AND the struct field that case arm
     assigns to is read somewhere outside the operatorconfig package.

     The last clause is the whole point. "Decoded" is not "consumed": a case arm
     writes a field, and a field nothing reads is a value that arrived and
     stopped. Six parameters passed this check on that technicality — three
     eval-runtime and kill-switch keys this repo writes, plus three
     model-artifacts keys landing-zone writes — while the code that needed them
     used hardcoded literals instead. Requiring a reader is what makes the rule
     mean what its name says.

     The operatorconfig package is excluded from the reader search on purpose.
     Its own test asserts every field is populated after a decode, which is a
     decode test and not a use; counting it would launder every dead field back
     into "consumed".
  3. The resource carries an `# ssm-consumer: <who>` comment, for a parameter
     published as a query surface rather than to code — the account's Athena
     handles, read by an analyst or a dashboard.

The marker in (3) is a claim, not a proof, and it is meant to be: it costs one
line to write and it puts the claim next to the resource, where the reviewer who
would have asked "consumed by what?" can see it. The accelerator-pool catalog
above would have needed one naming the CRD that reads it, and that is the
sentence somebody would have checked.

This checks one direction only — that what is written is read. The other
direction (that what is read is written) spans repos: landing-zone publishes
agent-iam, model-artifacts, observability and managed-monitoring into the same
tree, and a single-repo job cannot see it.

THE OTHER DIRECTION

Everything above walks the published set. That can only find a parameter written
with no reader; it can never find a READER WITH NO WRITER, because such a path
appears nowhere in the collection being walked. A check that iterates one
collection finds what is missing from the other, never what the walked
collection was never told about.

That gap was live when this was written. The operator reads

    /eks-agent-platform/<cluster>/<platform>/ses/domain

to bind a tenant's SES sending domain, and nothing in either landing-zone tree
writes it — verified with a positive control, not inferred from a quiet grep. A
Platform declaring the ses capability therefore gets no grant, reports Ready,
and the first symptom is a tenant workload failing to send mail. The reading
half was built and the writing half never was, and every check here ran from the
side that could not see it.

So the two sets are now compared rather than one being iterated.

WHAT COUNTS AS A CONSUMED PATH

Terraform `data "aws_ssm_parameter"` blocks, as before, and the operator's
specific-path reads. The latter are found by convention: a function whose name
ends in ParamPath returns an SSM parameter name. The convention is what makes
them findable: a specific-path read built inline, without going through such a
function or a Config.assign arm, would be invisible here in exactly the way an
unmarked human consumer is.

So every SSM read in the operator's code has to sit in the body of a function
KNOWN_READERS names. A read is a call of one of the four reads SSM serves a
parameter's value through, or one of them taken as a value, or a paginator over
the sweep or a parameter's history. Three of the four are the ones the
operator's SSM client declares. The fourth, GetParameterHistory, serves every
version's value, and since that client does not declare it, a read through it
comes through a client of its own, which this check sees all the same. A read
anywhere else fails the run, a package-level initializer included, and so does
an entry whose function no longer reads SSM. Each entry says how the keys its
function reads reach this check, and where those keys are
named outside the function, the run holds them to it: a list of keys may hold
only keys a Config.assign arm decodes, and every call of a reader whose key its
caller passes must pass a *ParamPath builder's result, or the cluster's prefix
and a const an arm decodes. What a reader does with a key inside its own body is
its reviewer's to read.

The operator's GetParametersByPath sweep is not a consumed path. It reads a
subtree and ignores what it does not recognise, so it names nothing.

A consumed path is satisfied when this repo publishes it, or when a
`// ssm-producer: <who>` comment above the builder names who does. The marker is
a claim, like its ssm-consumer counterpart, and it is meant to be: it costs one
line and it puts the claim next to the reader, where the reviewer who doubts it
is standing.

THE LIST LANDING-ZONE CHECKS

The comparison above runs in this repository only, so a producer it names in
another repository is a claim this repository cannot check. The other half
runs in landing-zone. Every key read here whose producer claim names
landing-zone is listed in contracts/landing-zone-ssm.json, with the shape of its
path and the code that reads it. landing-zone's CI reads that file and fails on
any key its own aws_ssm_parameter resources do not publish.

The file is written by --manifest, and every run compares it with what the code
reads now, so it cannot fall behind a reader this gate finds: a Config.assign
arm, a *ParamPath builder or a Terraform data read. For the list to be
complete, a Terraform read of a key no component here writes has to name its
producer, as a `# ssm-producer:` line above the data block, just as the
operator's readers do. A claim opens with the repository and, where one does,
the component that publishes the key ("landing-zone's agent-iam component,
..."), and a claim this gate cannot read that way fails the run rather than
leaving its key off the list.

Usage: scripts/check-ssm-contract.py [--verbose | --manifest]
"""

from __future__ import annotations

import sys as _sys
from pathlib import Path as _Path

_sys.path.insert(0, str(_Path(__file__).resolve().parent))
from _source_text import strip_comments

import argparse
import difflib
import json

import re
import pathlib
import sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import EXIT_CANNOT_EVALUATE
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
COMPONENTS = REPO / "terraform" / "components"
OPERATORS = REPO / "operators"
OPERATOR_CONFIG = OPERATORS / "internal" / "operatorconfig" / "config.go"

class Reader:
    """A function the operator reads SSM in, and how the keys it reads reach this check.

    `how` says it in words. Where the keys are named outside the function, the
    gate holds them to it: each key in `keys_var`, a []string declared in the
    reader's file, must be one a Config.assign arm decodes, and every call of a
    reader whose key its caller passes must pass it in the form `callers_pass`
    names (see CALLER_KEY_FORMS). What a reader does with a key inside its own
    body is its reviewer's to read.
    """

    def __init__(self, how: str, keys_var: str | None = None, callers_pass: str | None = None):
        self.how = how
        self.keys_var = keys_var
        self.callers_pass = callers_pass


# Every function in the operator that reads SSM, and how the keys it reads
# reach this check. The keys are found only through the Config.assign arms and
# the *ParamPath builders, so a read outside these functions is a key the list
# landing-zone checks never holds.
KNOWN_READERS: dict[tuple[str, str], Reader] = {
    ("operators/internal/operatorconfig/config.go", "Load"): Reader(
        "the sweep of the cluster's prefix, which names no key; the keys it keeps are Config.assign arms",
    ),
    ("operators/internal/operatorconfig/config.go", "BaselineGuardrail"): Reader(
        "baselineGuardrailKeys, each a key a Config.assign arm decodes",
        keys_var="baselineGuardrailKeys",
    ),
    ("operators/internal/operatorconfig/config.go", "readOptional"): Reader(
        "the one key each caller passes: the cluster's prefix and a const a Config.assign arm decodes",
        callers_pass="arm",
    ),
    ("operators/internal/controller/platform_datastore_policy.go", "readSSMParameter"): Reader(
        "the path each caller passes, built by a *ParamPath builder",
        callers_pass="builder",
    ),
}

# The forms a caller may pass a reader its key in, each one a key this gate
# resolves: the result of a *ParamPath builder, called as the whole argument,
# or the cluster's prefix and a string const a Config.assign arm decodes.
CALLER_KEY_FORMS = {
    "builder": "a *ParamPath builder's result, as the whole argument",
    "arm": "clusterPrefix(...) + a const a Config.assign arm decodes",
}
ARM_KEY_ARG = re.compile(r"clusterPrefix\([^()]*\)\s*\+\s*(?P<const>[A-Za-z_]\w*)")
BUILDER_KEY_ARG = re.compile(r"(?P<builder>\w+ParamPath)\s*\(")

# A reference to one of the four reads SSM serves a parameter's value through,
# called or taken as a value: the three the operator's SSM client declares
# (awsclients.SSM), and GetParameterHistory, which that client does not; or to
# the paginator over GetParametersByPath or GetParameterHistory, which any
# client with that read satisfies. And a top-level function's declaration, its
# receiver if it has one, and its name.
SSM_READ = re.compile(
    r"\.(?P<method>GetParametersByPath|GetParameterHistory|GetParameters|GetParameter)\b"
    r"|\b(?P<paginator>NewGetParametersByPathPaginator|NewGetParameterHistoryPaginator)\b"
)
GO_FUNC = re.compile(r"^func\s+(?:\([^)]*\)\s*)?(?P<name>\w+)", re.M)
# The type keyword before a brace that opens a struct or interface type, not a body.
TYPE_BRACE = re.compile(r"\b(?:struct|interface)\s*$")


def _literal_end(src: str, start: int) -> int:
    """The index just past the string, raw string or rune literal opening at start."""
    quote = src[start]
    i = start + 1
    while i < len(src):
        if src[i] == "\\" and quote != "`":
            i += 2
        elif src[i] == quote:
            return i + 1
        else:
            i += 1
    return len(src)


def go_code(text: str) -> str:
    """Go source as code alone: comments blanked, and the inside of every string,
    raw string and rune literal blanked, with lengths and newlines kept. A brace
    or a method name in a literal is then not read as code, and offsets and line
    numbers still point into the file."""
    src = strip_comments(text, "go")
    out = list(src)
    i = 0
    while i < len(src):
        if src[i] in "\"'`":
            end = _literal_end(src, i)
            for k in range(i + 1, end - 1):
                if out[k] != "\n":
                    out[k] = " "
            i = end
        else:
            i += 1
    return "".join(out)


def closing(code: str, start: int) -> int:
    """The index of the bracket that closes the one at start, in go_code output;
    len(code) when it never closes."""
    depth = 0
    for i in range(start, len(code)):
        if code[i] in "([{":
            depth += 1
        elif code[i] in ")]}":
            depth -= 1
            if depth == 0:
                return i
    return len(code)


def go_func_bodies(code: str) -> list[tuple[str, int, int]]:
    """(name, start, end) of each top-level function's body in go_code output,
    from its opening brace to its closing one.

    The body opens at the first brace after the signature that neither the
    parameters nor a struct or interface type in the results open. A newline
    reached outside the parameters before any such brace ends a declaration
    with no body, as Go's semicolon rule has it.
    """
    bodies: list[tuple[str, int, int]] = []
    for m in GO_FUNC.finditer(code):
        i = m.end()
        while i < len(code):
            c = code[i]
            if c in "([":
                i = closing(code, i) + 1
            elif c == "{" and TYPE_BRACE.search(code, m.start(), i):
                i = closing(code, i) + 1
            elif c == "{":
                bodies.append((m.group("name"), i, closing(code, i)))
                break
            elif c == "\n":
                break
            else:
                i += 1
    return bodies


def enclosing_function(bodies: list[tuple[str, int, int]], at: int) -> str:
    """The top-level function whose body holds offset at, or "" outside every body."""
    return next((name for name, start, end in bodies if start < at < end), "")


def ssm_read_sites() -> list[tuple[str, str, int, str]]:
    """(file, enclosing function, line, read) for every SSM read in the operator's code.

    Read as code: a commented-out read, or a method name in a string, reads
    nothing. A read is credited to a function only when it sits in that
    function's body, a closure inside it included. One anywhere else, such as a
    package-level initializer, names "" as its function, which no reader matches.
    """
    sites: list[tuple[str, str, int, str]] = []
    for path in sorted(OPERATORS.rglob("*.go")):
        if path.name.endswith("_test.go"):
            continue
        code = go_code(path.read_text())
        bodies = go_func_bodies(code)
        for m in SSM_READ.finditer(code):
            sites.append((
                str(path.relative_to(REPO)),
                enclosing_function(bodies, m.start()),
                code.count("\n", 0, m.start()) + 1,
                m.group("method") or m.group("paginator"),
            ))
    return sites


def reader_problems(sites: list[tuple[str, str, int, str]]) -> tuple[list[str], list[str]]:
    """(reads outside a known reader, known readers that no longer read)."""
    unknown = [
        f"{file}:{line}  {fn or '(outside any function)'} reads through {read}"
        for file, fn, line, read in sites
        if (file, fn) not in KNOWN_READERS
    ]
    reading = {(file, fn) for file, fn, _, _ in sites}
    stale = [f"{file}  {fn}" for file, fn in KNOWN_READERS if (file, fn) not in reading]
    return unknown, stale


def call_arguments(code: str, open_paren: int) -> list[tuple[int, int]]:
    """(start, end) of each top-level argument of the call whose '(' is at open_paren."""
    close = closing(code, open_paren)
    spans: list[tuple[int, int]] = []
    depth, start = 0, open_paren + 1
    for i in range(open_paren + 1, close):
        if code[i] in "([{":
            depth += 1
        elif code[i] in ")]}":
            depth -= 1
        elif code[i] == "," and depth == 0:
            spans.append((start, i))
            start = i + 1
    if code[start:close].strip():
        spans.append((start, close))
    return spans


def caller_key_problem(form: str, key: str, key_code: str, builders: set[str],
                       arm_consts: dict[str, str], arm_keys: set[str]) -> str | None:
    """Why key, a call's key argument, is not in the form named, or None when it is."""
    if form == "builder":
        m = BUILDER_KEY_ARG.match(key_code)
        if not m or closing(key_code, m.end() - 1) != len(key_code) - 1:
            return f"passes {key}, which is not a *ParamPath builder's result alone"
        if m.group("builder") not in builders:
            return f"passes {m.group('builder')}(...), which is not a *ParamPath builder this gate reads"
        return None
    m = ARM_KEY_ARG.fullmatch(key_code)
    if not m:
        return f"passes {key}, which is not the cluster's prefix and a const"
    if arm_consts.get(m.group("const")) not in arm_keys:
        return f"passes {key}, whose {m.group('const')} is not a const a Config.assign arm decodes"
    return None


def reader_key_problems(builders: set[str], arm_keys: set[str]) -> tuple[list[str], int, int]:
    """(problems, calls checked, listed keys checked) for the keys named outside a reader.

    Each key a reader's keys_var lists must be a Config.assign arm's. Each call
    of a reader whose key its caller passes must pass it in the reader's form;
    the reader taken as a value fails, since the keys its calls pass then cannot
    be found.
    """
    arm_consts = go_string_consts(strip_comments(OPERATOR_CONFIG.read_text(), "go"))
    problems: list[str] = []
    calls = listed = 0
    files = [p for p in sorted(OPERATORS.rglob("*.go")) if not p.name.endswith("_test.go")]
    texts = {p: strip_comments(p.read_text(), "go") for p in files}
    codes = {p: go_code(p.read_text()) for p in files}
    for (file, fn), reader in KNOWN_READERS.items():
        if reader.keys_var:
            src = texts.get(REPO / file, "")
            m = re.search(rf"\bvar\s+{re.escape(reader.keys_var)}\s*=\s*\[\]string\{{(?P<keys>[^}}]*)\}}", src)
            keys = re.findall(r'"([^"\n]*)"', m.group("keys")) if m else []
            if not keys:
                problems.append(f"{file}  {fn}: no []string named {reader.keys_var} lists its keys")
            for key in keys:
                listed += 1
                if key not in arm_keys:
                    problems.append(f"{file}  {fn} reads {key}, which no Config.assign arm decodes")
        if not reader.callers_pass:
            continue
        # A reader whose key its caller passes is unexported, so only its own
        # package can call it; a function of the same name elsewhere is another.
        reference = re.compile(rf"\b{re.escape(fn)}\b")
        for path, code in codes.items():
            if path.parent != (REPO / file).parent:
                continue
            declared = {m.start("name") for m in GO_FUNC.finditer(code)}
            for m in reference.finditer(code):
                if m.start() in declared:
                    continue
                where = f"{path.relative_to(REPO)}:{code.count(chr(10), 0, m.start()) + 1}"
                call = re.match(r"\s*\(", code[m.end():])
                if not call:
                    problems.append(f"{where}  takes {fn} as a value, so the keys its calls pass cannot be found")
                    continue
                calls += 1
                args = call_arguments(code, m.end() + call.end() - 1)
                if not args:
                    problems.append(f"{where}  calls {fn} with no key")
                    continue
                start, end = args[-1]
                problem = caller_key_problem(
                    reader.callers_pass, " ".join(texts[path][start:end].split()), code[start:end].strip(),
                    builders, arm_consts, arm_keys,
                )
                if problem:
                    problems.append(f"{where}  {problem}; {fn} takes {CALLER_KEY_FORMS[reader.callers_pass]}")
    return problems, calls, listed


# The subtree the operator sweeps. A parameter under it is a candidate for rule
# (2); anything else — /eks-agent-platform/org/... — is not, because the sweep is
# rooted at the cluster name and never sees it.
CLUSTER_ROOT = "/eks-agent-platform/<var.cluster_name>/"


def normalize(expr: str, locals_map: dict[str, str]) -> str:
    """Resolve a name expression to a comparable shape.

    Interpolations of locals are substituted (there are only a handful, and all
    of them are plain string literals). Anything left — ${var.cluster_name} —
    keeps its identity rather than collapsing to a wildcard, so a parameter keyed
    by environment is never mistaken for one keyed by cluster.
    """
    value = expr
    for _ in range(5):  # locals can reference locals; bounded rather than recursive
        before = value

        def sub_local(m: re.Match[str]) -> str:
            return locals_map.get(m.group(1), m.group(0))

        value = re.sub(r"\$\{\s*local\.(\w+)\s*\}", sub_local, value)
        if value == before:
            break
    # Remaining interpolations keep their reference: ${var.x} -> <var.x>
    value = re.sub(r"\$\{\s*([\w.]+)\s*\}", r"<\1>", value)
    return value


def parse_locals(sources: list[str]) -> dict[str, str]:
    """Collect `key = "literal"` assignments from every locals block."""
    found: dict[str, str] = {}
    for src in sources:
        for block in re.finditer(r"\blocals\s*\{(.*?)\n\}", src, re.S):
            for m in re.finditer(r'^\s*(\w+)\s*=\s*"([^"\n]*)"\s*$', block.group(1), re.M):
                found[m.group(1)] = m.group(2)
    return found


HEADER = re.compile(r'(?P<kind>resource|data)\s+"aws_ssm_parameter"\s+"(?P<label>\w+)"\s*\{')
NAME = re.compile(r'\bname\s*=\s*"(?P<value>[^"\n]*)"')
CONSUMER = re.compile(r"#\s*ssm-consumer:\s*(?P<who>.+?)\s*$", re.M)
# The reader-side counterpart, written as a Go comment above the ParamPath
# builder: `// ssm-producer: landing-zone's agent-iam component`.
PRODUCER = re.compile(r"//\s*ssm-producer:\s*(?P<who>.+?)\s*$", re.M)
# The same claim on a Terraform read, as a hash comment above the data block.
TF_PRODUCER = re.compile(r"#\s*ssm-producer:\s*(?P<who>.+?)\s*$", re.M)
# A claim opens with the repository that publishes the key, and names the
# component when one does: "landing-zone's agent-iam component, …", or
# "landing-zone owns SES identities …" where none publishes it yet.
CLAIM = re.compile(r"^(?P<repo>[a-z][a-z0-9-]*)(?:'s\s+(?P<component>[a-z0-9-]+)\s+component\b)?")

# The list landing-zone's CI checks (see THE LIST LANDING-ZONE CHECKS above).
MANIFEST = REPO / "contracts" / "landing-zone-ssm.json"
MANIFEST_REPO = "landing-zone"
# The repositories a claim may name. landing-zone is the only one that checks a
# list, so a claim naming any other would keep its key off every list.
KNOWN_PRODUCERS = {MANIFEST_REPO}

# What each slot in a listed path stands for. Another repository reads the
# file, so a slot this vocabulary does not name fails the run rather than
# reaching it unexplained. Terraform spells the cluster <var.cluster_name>; the
# Go builders spell each slot as the argument their format string takes.
PLACEHOLDERS = {
    "cluster": "the EKS cluster's name",
    "platform": "a Platform's name, which tenant-substrate keys its paths by as the tenant",
    "datastore": "the name of a datastore the Platform declares (spec.datastores[].name)",
}
SLOTS = {"<var.cluster_name>": "cluster", "clusterName": "cluster", "platform": "platform", "datastore": "datastore"}
SPRINTF_ARGS = re.compile(r'Sprintf\(\s*"[^"\n]*"\s*,(?P<args>[^)]*)\)', re.S)
# A case arm names its key as a literal or as a const: `case ampEndpointKey:`.
CASE_ARM = re.compile(r'\s*case\s+(?:"(?P<lit>[^"]+)"|(?P<ident>[A-Za-z_]\w*)):')


def go_string_consts(src: str) -> dict[str, str]:
    """The string consts a Go file declares, alone or in a const block."""
    consts: dict[str, str] = {}
    for m in re.finditer(r'^const\s+(\w+)\s*(?:string\s*)?=\s*"([^"\n]*)"', src, re.M):
        consts[m.group(1)] = m.group(2)
    for block in re.finditer(r"^const\s*\((.*?)^\)", src, re.M | re.S):
        for m in re.finditer(r'^\s*(\w+)\s*(?:string\s*)?=\s*"([^"\n]*)"', block.group(1), re.M):
            consts[m.group(1)] = m.group(2)
    return consts


def arm_key(m: re.Match[str], consts: dict[str, str]) -> str:
    """The key a case arm decodes, its const resolved."""
    if m.group("lit") is not None:
        return m.group("lit")
    if m.group("ident") not in consts:
        print(
            f"ERROR: Config.assign has `case {m.group('ident')}:`, and {OPERATOR_CONFIG.name} declares no "
            "string const by that name; this check cannot resolve the key it decodes",
            file=sys.stderr,
        )
        sys.exit(EXIT_CANNOT_EVALUATE)
    return consts[m.group("ident")]
# A ParamPath builder returns the parameter name. Captured with its fmt template
# so the path can be compared against what terraform publishes.
PARAM_PATH_FN = re.compile(
    r"((?:^//[^\n]*\n)*)^func\s+(?P<fn>\w*ParamPath)\s*\([^)]*\)\s*string\s*\{"
    r"(?P<body>.*?)\n\}",
    re.M | re.S,
)
SSM_LITERAL = re.compile(r'"(?P<path>/eks-agent-platform/[^"\n]*)"')


def wildcard(name: str) -> str:
    """Collapse a path to the shape both sides can be compared in.

    Terraform names carry ${var.cluster_name}; Go templates carry %s. Neither
    resolves at check time and neither needs to: what matters is whether the
    same SLOTS in the same positions are published and consumed. Every
    substitution becomes *, so the two vocabularies meet.
    """
    out = re.sub(r"<[\w.]+>", "*", name)
    out = re.sub(r"%[sdv]", "*", out)
    return out.rstrip("/")


def block_body(src: str, open_brace: int) -> str:
    """Return the body of the block whose opening brace is at open_brace.

    Braces are counted outside double-quoted strings only, so a one-line block
    and an interpolation like "${local.prefix}/x" are both read correctly —
    the interpolation's closing brace lives inside a string and is not a block
    delimiter.
    """
    depth = 0
    in_string = False
    i = open_brace
    while i < len(src):
        c = src[i]
        if in_string:
            if c == "\\":
                i += 2
                continue
            if c == '"':
                in_string = False
        elif c == '"':
            in_string = True
        elif c == "{":
            depth += 1
        elif c == "}":
            depth -= 1
            if depth == 0:
                return src[open_brace + 1 : i]
        i += 1
    return src[open_brace + 1 :]


def leading_comments(src: str, start: int) -> str:
    """The contiguous run of comment lines immediately above a block.

    Exactly one newline is consumed, not every trailing blank: a comment
    separated from the resource by an empty line is a comment about something
    else, and must not be read as that resource's declaration.
    """
    head = src[:start].rstrip(" \t")
    if head.endswith("\n"):
        head = head[:-1]
    lines: list[str] = []
    while True:
        nl = head.rfind("\n")
        line = head[nl + 1 :].strip()
        if not line.startswith("#"):
            break
        lines.append(line)
        head = head[:nl] if nl >= 0 else ""
        if nl < 0:
            break
    return "\n".join(reversed(lines))


class Read:
    """A Terraform `data "aws_ssm_parameter"` read, with the producer it names."""

    def __init__(self, path: Path, label: str, name: str, producer: str | None):
        self.file = path
        self.label = label
        self.name = name
        self.producer = producer


class Param:
    def __init__(self, component: str, path: Path, label: str, name: str, consumer: str | None):
        self.component = component
        self.file = path
        self.label = label
        self.name = name
        self.consumer = consumer

    def __repr__(self) -> str:
        return f"{self.component}:{self.label}"


def collect() -> tuple[list[Param], list[Read]]:
    written: list[Param] = []
    reads: list[Read] = []

    for component_dir in sorted(p for p in COMPONENTS.iterdir() if p.is_dir()):
        files = sorted(component_dir.glob("*.tf"))
        locals_map = parse_locals([strip_comments(f.read_text(), "hcl") for f in files])

        for tf in files:
            # TWO VIEWS OF ONE FILE, chosen by what each check is asking.
            #
            # `raw` carries the `# ssm-consumer:` annotations — a comment, and
            # this gate's own vocabulary for "another repo reads this one". A
            # stripped view erases them and every cross-repo parameter reports as
            # unread. Measured: stripping this read turned four correctly
            # annotated parameters into findings, including
            # kill-switch/state_machine_arn, which the telemetry-pipeline
            # standard names as a published discovery path.
            #
            # `src` is the same file with comments blanked, and the resource
            # bodies are read from it — because a commented-out `name =` is not a
            # published parameter, and counting it as one let a parameter nobody
            # writes read as written.
            raw = tf.read_text()
            src = strip_comments(raw, "hcl")
            for m in HEADER.finditer(src):
                body = block_body(src, m.end() - 1)
                name_match = NAME.search(body)
                if not name_match:
                    # A name built by something other than a literal string. Fail
                    # loudly rather than skipping: a parameter this cannot read is
                    # a parameter it cannot check.
                    print(
                        f"ERROR {tf.relative_to(REPO)}: "
                        f'{m.group("kind")} "aws_ssm_parameter" "{m.group("label")}" '
                        "has no literal name; this check cannot resolve it",
                        file=sys.stderr,
                    )
                    sys.exit(EXIT_CANNOT_EVALUATE)
                resolved = normalize(name_match.group("value"), locals_map)

                if m.group("kind") == "data":
                    # RAW for the claim, as for ssm-consumer below.
                    claim = TF_PRODUCER.search(leading_comments(raw, m.start()))
                    reads.append(
                        Read(tf.relative_to(REPO), m.group("label"), resolved, claim.group("who") if claim else None)
                    )
                    continue

                # RAW: the annotation IS a comment, and it is what says another
                # repo reads this parameter. The resource body above is read from
                # the stripped view; this one line is the other half of the same
                # view-per-check split.
                declared = CONSUMER.search(leading_comments(raw, m.start()))
                written.append(
                    Param(
                        component_dir.name,
                        tf.relative_to(REPO),
                        m.group("label"),
                        resolved,
                        declared.group("who") if declared else None,
                    )
                )

    return written, reads


class ConsumedPath:
    def __init__(self, fn: str, file: Path, path: str, producer: str | None, args: list[str]):
        self.fn = fn
        self.file = file
        self.path = path
        self.producer = producer
        # The format string's arguments, in order: what each %s stands for.
        self.args = args

    def __repr__(self) -> str:
        return f"{self.fn}"


def collect_consumed() -> list[ConsumedPath]:
    """The operator's specific-path SSM reads, by convention.

    A function named *ParamPath returns an SSM parameter name; its comment block
    may carry `// ssm-producer:` naming who writes it. The convention is the
    whole discovery mechanism, so if it finds none at all that is a parse
    failure rather than a clean tree — the same reasoning as the Config.assign
    arm-count guard below.
    """
    found: list[ConsumedPath] = []
    for path in sorted(OPERATORS.rglob("*.go")):
        if path.name.endswith("_test.go"):
            continue
        # RAW, deliberately. The `// ssm-producer:` marker this function reads IS
        # a comment — it is the gate's own vocabulary for "another repo writes
        # this one" — so a stripped view here erases the annotation and reports
        # every cross-repo parameter as unpublished. Measured: stripping dropped
        # producers from 22 to 19 and turned three correctly-annotated reads into
        # findings.
        #
        # The sibling sites below DO strip, and the difference is what each is
        # asking. A commented-out `case` arm is not a live assignment and a
        # commented-out field reference is not a use; a commented-out annotation
        # is still the annotation.
        src = path.read_text()
        for m in PARAM_PATH_FN.finditer(src):
            lit = SSM_LITERAL.search(m.group("body"))
            if not lit:
                print(
                    f"ERROR {path.relative_to(REPO)}: {m.group('fn')} returns no "
                    "/eks-agent-platform literal; this check cannot resolve what it reads",
                    file=sys.stderr,
                )
                sys.exit(EXIT_CANNOT_EVALUATE)
            declared = PRODUCER.search(m.group(1) or "")
            call = SPRINTF_ARGS.search(m.group("body"))
            found.append(
                ConsumedPath(
                    m.group("fn"),
                    path.relative_to(REPO),
                    lit.group("path"),
                    declared.group("who") if declared else None,
                    [a.strip() for a in call.group("args").split(",")] if call else [],
                )
            )
    if not found:
        print(
            "ERROR: found no *ParamPath builders under operators/; the convention this "
            "check discovers consumers by is not matching, and every reader would look "
            "satisfied",
            file=sys.stderr,
        )
        sys.exit(EXIT_CANNOT_EVALUATE)
    return found


def operator_producers() -> dict[str, str]:
    """{key: the producer it names} for each case arm naming another repo.

    Read from the RAW source: the annotation IS a comment, and the stripped view
    this gate uses for code erases it. Same view-per-check split the terraform
    walk makes, for the same reason.
    """
    raw = OPERATOR_CONFIG.read_text()
    consts = go_string_consts(strip_comments(raw, "go"))
    out: dict[str, str] = {}
    lines = raw.split("\n")
    for i, line in enumerate(lines):
        m = CASE_ARM.match(line)
        if not m:
            continue
        for prev in reversed(lines[max(0, i - 4) : i]):
            claim = PRODUCER.search(prev)
            if claim:
                out[arm_key(m, consts)] = claim.group("who")
                break
            if not prev.strip().startswith("//"):
                break
    return out


def operator_keys() -> dict[str, str]:
    """{relative key: the Config field its case arm assigns}."""
    src = strip_comments(OPERATOR_CONFIG.read_text(), "go")
    body = re.search(r"func \(c \*Config\) assign\(.*?\n\}", src, re.S)
    if not body:
        print(f"ERROR: cannot find Config.assign in {OPERATOR_CONFIG}", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    consts = go_string_consts(src)
    keys = {
        arm_key(m, consts): m.group("field")
        for m in re.finditer(
            r'case\s+(?:"(?P<lit>[^"]+)"|(?P<ident>[A-Za-z_]\w*)):\s*\n\s*c\.(?P<field>\w+)\s*=', body.group(0)
        )
    }
    if len(keys) < 10:
        print(
            f"ERROR: found only {len(keys)} case arms in Config.assign; the parse is wrong "
            "and every operator-consumed parameter would look like an orphan",
            file=sys.stderr,
        )
        sys.exit(EXIT_CANNOT_EVALUATE)
    return keys


def live_fields() -> set[str]:
    """Config fields read somewhere outside the operatorconfig package.

    A field assigned by a case arm and referenced nowhere else is a value the
    operator decodes and drops. Its own package is excluded: load_test.go
    asserts each field is populated after a decode, which proves the decode and
    nothing about consumption.
    """
    live: set[str] = set()
    for path in sorted(OPERATORS.rglob("*.go")):
        if OPERATOR_CONFIG.parent in path.parents:
            continue
        for m in re.finditer(r"\.([A-Z]\w*)\b", strip_comments(path.read_text(), "go")):
            live.add(m.group(1))
    if not live:
        print(
            f"ERROR: found no field references anywhere under {OPERATORS}; the walk "
            "is not seeing the tree and every field would look dead",
            file=sys.stderr,
        )
        sys.exit(EXIT_CANNOT_EVALUATE)
    return live


def render(path: str, args: list[str] | None = None) -> str:
    """A path's display form, every slot named from PLACEHOLDERS.

    Terraform slots arrive as <var.x>. A Go builder's %s slots take the names of
    its format string's arguments, in order, and each argument has to be a bare
    identifier: an expression would put a slot in the list that nothing names.
    Raises ValueError, with the reason, for a slot the vocabulary does not name.
    """
    out = path
    if args is not None:
        if out.count("%s") != len(args):
            raise ValueError(f"{path} has {out.count('%s')} slots and its format string {len(args)} arguments")
        for arg in args:
            if not re.fullmatch(r"[A-Za-z_]\w*", arg):
                raise ValueError(f"{path} fills a slot with {arg!r}, which is not a bare identifier")
            out = out.replace("%s", "<" + arg + ">", 1)

    def slot(m: re.Match[str]) -> str:
        key = m.group(0) if m.group(0) in SLOTS else m.group(1)
        if key not in SLOTS:
            raise ValueError(f"{path} has a slot, {m.group(0)}, that no placeholder names")
        return "{" + SLOTS[key] + "}"

    return re.sub(r"<([\w.]+)>", slot, out)


def landing_zone_manifest(
    reads: list[Read], written_names: set[str], consumed_paths: list[ConsumedPath], arms: dict[str, str]
) -> tuple[str, list[str]]:
    """contracts/landing-zone-ssm.json as this tree's readers make it, and what stops it.

    One entry per path shape, naming the component its readers' claims name
    (null where a claim names landing-zone and no component) and every reader,
    so a key landing-zone stops publishing points at what breaks. A claim this
    gate cannot read, one naming a repository it does not know, a slot nothing
    names, and two readers naming different components for one key are each a
    problem, returned rather than skipped: any of them would leave the list
    short of a key the code reads.
    """
    entries: dict[str, dict] = {}
    problems: list[str] = []

    def add(raw_path: str, claim: str, reader: str, args: list[str] | None = None) -> None:
        m = CLAIM.match(claim)
        if not m:
            problems.append(f"{reader}: the claim {claim!r} does not open with the repository that publishes the key")
            return
        if m.group("repo") not in KNOWN_PRODUCERS:
            problems.append(
                f"{reader}: the claim names {m.group('repo')!r}, which is not a repository this gate knows "
                f"as a producer ({', '.join(sorted(KNOWN_PRODUCERS))})"
            )
            return
        try:
            display = render(raw_path, args)
        except ValueError as e:
            problems.append(f"{reader}: {e}")
            return
        shape = wildcard(raw_path)
        entry = entries.setdefault(
            shape, {"path": display, "shape": shape, "component": m.group("component"), "readers": []}
        )
        if entry["component"] != m.group("component"):
            problems.append(
                f"{shape}: {', '.join(entry['readers'])} names landing-zone's {entry['component']} component, "
                f"and {reader} its {m.group('component')} component"
            )
            return
        if reader not in entry["readers"]:
            entry["readers"].append(reader)

    for key, claim in arms.items():
        add(CLUSTER_ROOT + key, claim, f"{OPERATOR_CONFIG.relative_to(REPO)} (Config.assign)")
    for c in consumed_paths:
        if c.producer:
            add(c.path, c.producer, f"{c.file} ({c.fn})", c.args)
    for r in reads:
        if r.producer and r.name not in written_names:
            add(r.name, r.producer, f"{r.file} (data.aws_ssm_parameter.{r.label})")

    keys = sorted(entries.values(), key=lambda e: e["path"])
    for e in keys:
        e["readers"].sort()
    doc = {
        "description": (
            "The SSM parameters nanohype/eks-agent-platform reads and names landing-zone as "
            "publishing. landing-zone's CI checks that it publishes each one. Written by "
            "scripts/check-ssm-contract.py --manifest; contracts/README.md describes the format."
        ),
        "placeholders": {"{" + k + "}": v for k, v in PLACEHOLDERS.items()},
        "keys": keys,
    }
    return json.dumps(doc, indent=2) + "\n", problems


def main(args: argparse.Namespace) -> int:
    verbose = args.verbose
    emit = args.manifest

    written, reads = collect()
    read = {r.name for r in reads}
    keys = operator_keys()
    live = live_fields()
    consumed_paths = collect_consumed()

    # Every SSM read sits in a function this gate knows, and every key named
    # outside such a function is one it resolves, so no key is read past the
    # conventions it finds keys by.
    sites = ssm_read_sites()
    if not sites:
        print(
            "ERROR: found no SSM read under operators/; the call pattern this check "
            "looks for is not matching, and every read would look accounted for",
            file=sys.stderr,
        )
        sys.exit(EXIT_CANNOT_EVALUATE)
    unknown, stale = reader_problems(sites)
    key_problems, reader_calls, listed_keys = reader_key_problems(
        {c.fn for c in consumed_paths}, set(keys),
    )
    if unknown or stale or key_problems:
        out = sys.stderr if emit else sys.stdout
        if unknown:
            print("These SSM reads are in functions this gate does not know as readers:", file=out)
            print(file=out)
            for site in unknown:
                print(f"  {site}", file=out)
            print(file=out)
            print("This gate finds the keys the operator reads through the Config.assign arms and", file=out)
            print("the *ParamPath builders, and the list landing-zone checks is made from those. A", file=out)
            print("key read anywhere else can go unpublished with every check green. Read it", file=out)
            print("through one of the two, then add the function to KNOWN_READERS with how its", file=out)
            print("keys reach this check.", file=out)
        if stale:
            print("KNOWN_READERS names functions that no longer read SSM; delete their entries:", file=out)
            print(file=out)
            for entry in stale:
                print(f"  {entry}", file=out)
        if key_problems:
            if unknown or stale:
                print(file=out)
            print("These keys reach a known reader in a form this gate cannot resolve:", file=out)
            print(file=out)
            for problem in key_problems:
                print(f"  {problem}", file=out)
            print(file=out)
            print("A key a reader is handed some other way can go unpublished with every check", file=out)
            print("green. Build it with a *ParamPath builder, or decode it with a Config.assign arm", file=out)
            print("and pass that arm's const.", file=out)
        return 1
    if not emit:
        print(
            f"{len(sites)} SSM reads, each in one of the {len(KNOWN_READERS)} known readers; "
            f"{reader_calls} calls pass their reader a key this gate resolves, "
            f"and {listed_keys} listed keys are Config.assign arms"
        )

    # A Terraform read of a key no component here writes, with no claim naming
    # who does. It is the same broken contract the builders below are held to,
    # and without the claim the key cannot reach the list landing-zone checks.
    written_names = {p.name for p in written}
    unclaimed = [r for r in reads if r.name not in written_names and not r.producer]
    if unclaimed:
        # To stderr under --manifest, whose stdout is redirected into the file.
        out = sys.stderr if emit else sys.stdout
        print("These keys are read by Terraform, nothing in this repo writes them, and no", file=out)
        print("line above the read names who does:", file=out)
        print(file=out)
        for r in unclaimed:
            print(f"  {r.name}", file=out)
            print(f"      read by {r.file}  (data.aws_ssm_parameter.{r.label})", file=out)
        print(file=out)
        print("Name the producer above the data block, as the operator's readers do:", file=out)
        print(file=out)
        print("      # ssm-producer: landing-zone's agent-iam component.", file=out)
        print('      data "aws_ssm_parameter" "operator_role_arn" {', file=out)
        return 1

    manifest, problems = landing_zone_manifest(reads, written_names, consumed_paths, operator_producers())
    if problems:
        out = sys.stderr if emit else sys.stdout
        print(f"{MANIFEST.relative_to(REPO)} cannot be built from these producer claims:", file=out)
        print(file=out)
        for problem in problems:
            print(f"  {problem}", file=out)
        print(file=out)
        print("A claim opens with the repository that publishes the key and, where one does,", file=out)
        print("the component: `ssm-producer: landing-zone's agent-iam component, ...`.", file=out)
        return 1
    if emit:
        sys.stdout.write(manifest)
        return 0

    # The set comparison. Published shapes come from what terraform writes;
    # consumed shapes from what the operator reads by name. Both are collapsed
    # to their slot shape so ${var.cluster_name} and %s meet.
    published_shapes = {wildcard(p.name) for p in written}
    unproduced: list[ConsumedPath] = []
    declared_elsewhere: list[ConsumedPath] = []
    for c in consumed_paths:
        if wildcard(c.path) in published_shapes:
            continue
        if c.producer:
            declared_elsewhere.append(c)
        else:
            unproduced.append(c)

    # A field decoded from a parameter and read by nothing. Reported separately
    # from orphan parameters because the remedy differs: the parameter may have
    # a legitimate non-code consumer, while the field never does.
    dead_fields = sorted(
        (key, field) for key, field in keys.items() if field not in live
    )

    if not written:
        print("ERROR: no aws_ssm_parameter resources found; the walk is not seeing the tree", file=sys.stderr)
        return EXIT_CANNOT_EVALUATE

    orphans: list[Param] = []
    consumed: list[tuple[Param, str]] = []

    for p in written:
        if p.name in read:
            consumed.append((p, "read by a component in this repo"))
        elif (
            p.name.startswith(CLUSTER_ROOT)
            and keys.get(p.name[len(CLUSTER_ROOT):]) in live
        ):
            field = keys[p.name[len(CLUSTER_ROOT):]]
            consumed.append((p, f"decoded into Config.{field}, which is read by the operator"))
        elif p.consumer:
            consumed.append((p, f"declared: {p.consumer}"))
        else:
            orphans.append(p)

    if verbose:
        for p, why in consumed:
            print(f"  ok  {p.name}\n        {p} — {why}")

    print(f"{len(written)} parameters published, {len(consumed)} consumed, {len(orphans)} unaccounted for")

    if dead_fields:
        print()
        print("These parameters are decoded into a Config field that nothing reads:")
        print()
        for key, field in dead_fields:
            print(f"  {CLUSTER_ROOT}{key}")
            print(f"      assigned to Config.{field}, referenced nowhere outside operatorconfig")
        print()
        print("Decoding is not consuming. Either wire the field to the code that needs it —")
        print("the usual finding is a literal hardcoded where the field should have been — or")
        print("delete the field, the case arm, and the parameter together.")
        print()

    if verbose:
        for c in declared_elsewhere:
            print(f"  ok  {c.path}\n        {c} — produced by: {c.producer}")

    print(
        f"{len(consumed_paths)} parameters consumed by name, "
        f"{len(consumed_paths) - len(unproduced)} produced, {len(unproduced)} unaccounted for"
    )

    # A decoded key nothing publishes. This is a THIRD direction, and it was
    # open: the other two compare parameters against path-built reads, while a
    # Config.assign arm names its key as a literal and is matched by neither. A
    # parameter that vanishes — the producer deleted, commented out, or renamed —
    # leaves the arm decoding a key that never arrives, and the operator treats
    # absent as not-configured, so the capability is silently off.
    externally_produced = operator_producers()
    undelivered = sorted(
        (k, f) for k, f in keys.items()
        if CLUSTER_ROOT + k not in {p.name for p in written} and k not in externally_produced
    )
    if undelivered:
        print()
        print("These keys are decoded by the operator and nothing in this repo publishes them:")
        print()
        for k, f in undelivered:
            print(f"  {CLUSTER_ROOT}{k}")
            print(f"      decoded into Config.{f}, and no aws_ssm_parameter writes it")
        print()
        print("The operator reads absent as 'not configured', so the capability is off while")
        print("everything reports healthy. Either publish it here, or if another repo owns")
        print("the prefix say so above the case arm:")
        print()
        print("      // ssm-producer: landing-zone's agent-iam component, which owns this prefix.")
        print('      case "agent-iam/operator_role_arn":')
        print()
        return 1

    if unproduced:
        print()
        print("These parameters are read and nothing writes them:")
        print()
        for c in unproduced:
            print(f"  {c.path}")
            print(f"      read by {c.file}  ({c.fn})")
        print()
        print("A reader with no writer is the same broken contract as a writer with no")
        print("reader, and it fails the other way round: the read returns nothing, the")
        print("caller treats absent as 'not configured', and the feature is silently off")
        print("while everything reports healthy.")
        print()
        print("If another repo publishes it — landing-zone owns the account-level")
        print("identities — say so above the builder:")
        print()
        print("      // ssm-producer: landing-zone's agent-iam component")
        print("      func tenantKeyParamPath(clusterName, platform string) string {")
        print()
        print("If nothing publishes it anywhere, that is the finding: either build the")
        print("producer or drop the read, but do not leave a capability whose grant")
        print("depends on a parameter no one writes.")
        return 1

    if orphans:
        print()
        print("These parameters are written and nothing reads them:")
        print()
        for p in orphans:
            print(f"  {p.name}")
            print(f"      written by {p.file}  ({p.label})")
        print()
        print("Each one needs a consumer or a deletion. If it is genuinely published for")
        print("a human — an Athena handle an analyst queries, say — put a line above the")
        print("resource naming who reads it:")
        print()
        print("      # ssm-consumer: the account's Athena query surface, read by hand")
        print("      resource \"aws_ssm_parameter\" \"reconciliation_view\" {")
        print()
        print("A parameter with no reader and no such line is a contract with one side.")
        return 1

    committed = MANIFEST.read_text() if MANIFEST.exists() else ""
    if committed != manifest:
        print()
        print(f"{MANIFEST.relative_to(REPO)} is not the list this tree's readers make:")
        print()
        sys.stdout.writelines(
            difflib.unified_diff(
                committed.splitlines(keepends=True),
                manifest.splitlines(keepends=True),
                f"{MANIFEST.relative_to(REPO)} (committed)",
                "what the readers make",
            )
        )
        print()
        print("landing-zone's CI checks the committed file, so a reader added here is a key it")
        print("never looks for. Write it again and commit it:")
        print()
        print(f"      scripts/check-ssm-contract.py --manifest > {MANIFEST.relative_to(REPO)}")
        return 1

    if dead_fields:
        return 1
    return 0



# Argument parsing is strict on purpose: a gate that ignores argv cannot tell a
# renamed flag from a correct one, so a CI step naming a mode this script does
# not have would keep exiting 0. scripts/check-gates.py asserts this for every
# gate here.
def _parse_args() -> argparse.Namespace:
    ap = argparse.ArgumentParser(description=__doc__)
    mode = ap.add_mutually_exclusive_group()
    mode.add_argument('--verbose', action='store_true', help='print every parameter compared, not only the mismatches')
    mode.add_argument('--manifest', action='store_true', help=f'print {MANIFEST.relative_to(REPO)} as the readers make it, and exit')
    return ap.parse_args()


if __name__ == "__main__":
    sys.exit(main(_parse_args()))
