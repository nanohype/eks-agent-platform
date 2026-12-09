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

# A flag as passed on the command line, with one dash or two, since Go's flag
# package takes either. Not after a word character or a dash, so the hyphens
# inside a flag's own name do not read as flags of their own.
PASSED_FLAG = re.compile(r"(?<![\w-])--?([a-z][a-z0-9-]*)")

# The name argument of a registration through the flag package's own
# functions: flag.StringVar(&x, "name", ...), every other flag.<Type>Var,
# flag.Var and flag.TextVar, which take the name second; and flag.String("name",
# ...), the other value-returning forms, flag.Func and flag.BoolFunc, which take
# it first.
DEFINED_FLAG = re.compile(
    r'flag\.\w*Var\([^,]+,\s*"([a-z][a-z0-9-]*)"'
    r'|flag\.(?:Bool|Int|Int64|Uint|Uint64|String|Float64|Duration|Func|BoolFunc)\(\s*"([a-z][a-z0-9-]*)"'
)


def passed_flags(deployment: str) -> list[str] | None:
    """Every flag the Deployment's container args pass, sorted; None when it has no args block.

    Read from the args block alone: a `--flag` named anywhere else in the
    template, in a comment or an env value, is not passed.
    """
    block = ARGS_BLOCK.search(strip_comments(deployment, "yaml"))
    if not block:
        return None
    return sorted(set(PASSED_FLAG.findall(block.group(2))))


def defined_flags(main_go: str) -> set[str]:
    """Every flag main.go registers through the flag package's own functions.

    Read as code, so a registration inside a comment defines nothing: a chart
    passing a flag whose definition was commented out would otherwise pass,
    while the binary exits on the unknown argument at startup.

    A flag a library registers on main.go's behalf is not read, since its name
    is not in main.go: zap's, through opts.BindFlags, and controller-runtime's
    --kubeconfig. A chart passing one is reported as undefined, which fails
    closed.
    """
    return {a or b for a, b in DEFINED_FLAG.findall(strip_comments(main_go, "go"))}
