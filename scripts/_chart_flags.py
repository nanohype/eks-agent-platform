"""The flags the operator chart passes, and the flags an operator binary defines.

One reading for both gates that compare them: check-chart-args.py holds the
chart to the binary built from the same tree, on every pull request, and
check-runtime-contract.py holds it to the binary its appVersion names, before
the chart is published. Two readings could disagree about what the chart
passes, and the gate that read less would pass what the other refuses.
"""

from __future__ import annotations

import re

from _source_text import strip_comments

# The container's args list: the `args:` key and every line indented deeper than
# it, so the scan stops at the sibling `env:` key rather than running to EOF.
ARGS_BLOCK = re.compile(r"^(\s*)args:\s*$\n((?:\1[ \t].*\n|[ \t]*\n)*)", re.M)

# A long flag as passed on the command line. Lowercase-and-dashes matches the
# convention every flag in this binary already follows.
PASSED_FLAG = re.compile(r"--([a-z][a-z0-9-]*)")

# The name argument of a flag registration: flag.StringVar(&x, "name", ...) and
# every other flag.<Type>Var in the package.
DEFINED_FLAG = re.compile(r'flag\.\w+Var\([^,]+,\s*"([a-z][a-z0-9-]*)"')


def passed_flags(deployment: str) -> list[str] | None:
    """Every flag the Deployment's container args pass, sorted; None when it has no args block.

    Scoped to the args block rather than the whole file. A bare `- --x` and a
    quoted `- "--x=1"` render identically to Helm, so a whole-file scan can be
    defeated by quoting, and a `--flag` mentioned in a comment elsewhere in the
    template would otherwise be read as passed.
    """
    block = ARGS_BLOCK.search(strip_comments(deployment, "yaml"))
    if not block:
        return None
    return sorted(set(PASSED_FLAG.findall(block.group(2))))


def defined_flags(main_go: str) -> set[str]:
    """Every flag main.go registers, read as code rather than as text.

    A commented-out flag.StringVar still looks like a definition, so a chart
    passing a flag the binary no longer defines passed check-chart-args.py
    while the binary's flag package exited on the unknown argument and every
    operator pod crashlooped at startup, the exact failure both gates exist to
    prevent. Verified by commenting one out and watching the gate pass.
    """
    return set(DEFINED_FLAG.findall(strip_comments(main_go, "go")))
