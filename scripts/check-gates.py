#!/usr/bin/env python3
"""A gate over the gates: every check script must be able to reject.

A check that cannot fail is worse than no check, because it reports success and
the reported success is what everything downstream reads. This repo's evidence
that a dimension holds is largely "a gate covers it", so the gates themselves
are load-bearing and nothing was holding them to a standard.

Two failure modes, both silent, both found by inspection rather than by anything
failing:

  * A gate that ACCEPTS an unknown argument. CI invokes several gates with a
    flag. If the script parses argv by scanning for the flags it knows and
    ignores the rest, then a renamed flag, a typo, or a flag deleted from the
    script leaves the CI step passing an argument to nothing. The step still
    runs, still exits 0, and the reader of the workflow believes the mode named
    in the step is the mode that ran.

  * A flag CI passes that the gate does not DECLARE. The same defect from the
    other side, and the one worth checking separately: reading the workflow
    tells you what CI intends, reading the script tells you what it does, and
    nobody reads both.

WHAT THIS ASSERTS

  1. Every scripts/check-*.py rejects an unrecognized argument with a non-zero
     exit. This is what argparse does by default; the gates that hand-roll an
     argv scan are the ones that do not. And it accepts a flag it declares: the
     flag draws no usage error within the window, after which the gate is
     interrupted rather than waited for.

  2. Every flag any workflow passes to a gate is a flag that gate declares.
     Parsed out of the workflow files, so a step added later is covered without
     editing this list.

  3. Probing a gate leaves every path git reports as it was: no path changes
     status, and no changed or untracked file changes content. The probe
     interrupts gates mid-run, and check-controls.py mutates real files while it
     runs. Ignored paths are outside the comparison.

WHAT IT DOES NOT ASSERT, AND WHY THAT IS STATED HERE

Not every gate carries a --self-test. Two do, and a self-test is the stronger
property — it proves the gate rejects a case it is meant to reject, where this
only proves it rejects nonsense. The weaker invariant is enforced because it is
enforceable for every gate today; a --self-test asserting nothing in particular
would itself be a check that cannot fail, which is the defect this file exists
to prevent. Gates gaining real self-tests is the next increment, and this script
is where that assertion goes when they do.

A declared flag refused LATE reads as accepted. argparse refuses at parse time,
before a gate does any work, so the accept half waits for a usage error only as
long as the window and then interrupts the gate. A gate that calls
parser.error() after its window of work would pass. Waiting for every gate to
finish would make this check as slow as its slowest gate — check-controls.py
--list runs every gate twice per control — and a run that outlived its time
limit would fail the check on a gate that parses strictly.

    scripts/check-gates.py [--list] [--self-test]
"""

from __future__ import annotations

import argparse
import ast
import contextlib
import hashlib
import os
import pathlib
import re
import signal
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import EXIT_CANNOT_EVALUATE, require_binary  # noqa: E402

ROOT = pathlib.Path(__file__).resolve().parent.parent
SCRIPTS = ROOT / "scripts"
WORKFLOWS = ROOT / ".github" / "workflows"

# An argument no gate will ever declare. Long enough that a substring match
# against a real flag is not possible.
NONSENSE = "--check-gates-nonsense-argument"

# `./scripts/check-foo.py --flag --other` inside a workflow `run:` line.
INVOCATION = re.compile(r"(?:\./)?scripts/(check-[a-z0-9-]+\.py)((?:\s+--[a-z0-9-]+(?:=\S+)?)*)")
FLAG = re.compile(r"--[a-z0-9-]+")


# The floor's own blind spot, named rather than left to be discovered.
#
# Probing this file from this file re-invokes it once per gate, recursively, and
# never returns — so check-gates.py is the one gate its own floor does not hold.
# Nothing here proves this script parses argv strictly; that rests on reading it
# and on its --self-test, which is testimony about itself by exactly the standard
# this file exists to enforce elsewhere.
SELF = "check-gates.py"

# The gate scripts exist in any tree that holds this file, so their count proves
# nothing about the repository. The CI invocations do: run against a tree with no
# .github/, this check probed every gate and passed while reading zero workflows.
# Set under the real count, for the reason check-shell-portability states.
MIN_CI_INVOCATIONS = 15


def gates() -> list[pathlib.Path]:
    found = sorted(p for p in SCRIPTS.glob("check-*.py") if p.name != SELF)
    if not found:
        sys.exit(
            f"check-gates: no check-*.py under {SCRIPTS.relative_to(ROOT)}. "
            "Finding no gate and having no gates to find produce the same silence, "
            "so this is an error rather than a pass."
        )
    return found


# argparse exits 2 on an unrecognized argument. That number is the OBSERVATION;
# anything the gate prints about itself is testimony.
#
# The distinction is not pedantic — it is the whole floor. A four-line script
# that runs no check, prints "unrecognized argument" and exits 1 satisfied the
# previous form of this function, because that form read the gate's own stderr
# for words like "unrecognized". The subject was being asked to describe its own
# behaviour and believed. Verified by writing exactly that script and watching it
# pass as one of twenty-one healthy gates.
ARGPARSE_USAGE_EXIT = 2

# How long a gate handed NONSENSE may run before it counts as not refusing it.
# A gate that refuses exits at parse time; one that does not runs its whole
# check, and this bounds that.
REJECT_LIMIT = 300.0

# How long a declared flag has to draw a usage error before the gate counts as
# having accepted it. argparse refuses at parse time, before a gate does any
# work, so a refusal of a declared flag comes as fast as the refusal of NONSENSE
# the reject half has just timed. The window is that time several times over,
# and never shorter than the floor, which absorbs interpreter start-up on a busy
# runner.
ACCEPT_WINDOW_FLOOR = 5.0
ACCEPT_WINDOW_FACTOR = 4

# A gate still running when its window closes is interrupted as Ctrl-C would
# interrupt it: SIGINT to its process group. Python raises KeyboardInterrupt, so
# `finally` blocks and context managers run, and check-controls.py restores the
# files it mutates in exactly such a block. SIGTERM's default action would end
# the gate without running them. The group is killed once the gate has exited,
# once the grace runs out, or once this script is interrupted again during it.
INTERRUPT_GRACE = 60.0


def _lead_own_group() -> None:
    """Runs in the child between fork and exec.

    Its own process group lets one signal reach the gate and every process it
    started. SIGINT goes back to its default because a child inherits an ignored
    signal: started as a background job of a non-interactive shell, this script
    has SIGINT ignored, and a gate inheriting that installs no KeyboardInterrupt
    handler, so the interrupt would do nothing until the kill.
    """
    os.setpgid(0, 0)
    signal.signal(signal.SIGINT, signal.SIG_DFL)


def interrupt(proc: subprocess.Popen[bytes]) -> None:
    """SIGINT the gate's process group, give it the grace to clean up, then kill
    the group: the gate if it is still there, and every process it started."""
    with contextlib.suppress(ProcessLookupError):
        os.killpg(proc.pid, signal.SIGINT)
    try:
        with contextlib.suppress(subprocess.TimeoutExpired):
            proc.wait(timeout=INTERRUPT_GRACE)
    finally:
        # Reached when the grace runs out or the gate exits, and also when this
        # script is interrupted again while it waits, so no path leaves the
        # group running.
        with contextlib.suppress(ProcessLookupError):
            os.killpg(proc.pid, signal.SIGKILL)
        proc.wait()


def run_within(gate: pathlib.Path, args: list[str], limit: float) -> int | None:
    """The gate's exit status, or None if it was still running when `limit` passed.

    Output goes nowhere: only the exit status is read, and a pipe nobody drains
    stalls a gate that writes more than the pipe holds.
    """
    # preexec_fn rather than process_group: the reset of SIGINT needs it, and
    # this script runs no threads for it to be unsafe with.
    proc = subprocess.Popen(
        [sys.executable, str(gate), *args],
        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        cwd=ROOT, preexec_fn=_lead_own_group,  # noqa: PLW1509
    )
    try:
        return proc.wait(timeout=limit)
    except subprocess.TimeoutExpired:
        return None
    finally:
        # Also reached when this script is itself stopped mid-wait, by Ctrl-C or
        # by the SIGTERM main() turns into one. The gate leads its own group, so
        # neither signal reaches it, and left running it would go on mutating
        # files after this script had gone.
        if proc.poll() is None:
            interrupt(proc)


def parses_argv_strictly(gate: pathlib.Path, declared: set[str]) -> tuple[bool, str]:
    """Does the gate distinguish an argument it declares from one it does not?

    Two halves, and they cannot be satisfied by the same evidence — that is the
    point of testing both. A gate that exits 2 on everything fails the accept
    half; one that exits 2 on nothing fails the reject half. Neither can be
    faked by a script that does no work, because a script that does no work
    cannot tell the two invocations apart.

    Only exit status is read. Nothing the gate writes is consulted.
    """
    # REJECT half: an argument nothing declares must be refused as a usage error.
    started = time.monotonic()
    refused = run_within(gate, [NONSENSE], REJECT_LIMIT)
    took = time.monotonic() - started
    if refused != ARGPARSE_USAGE_EXIT:
        return False, (
            f"an unrecognized argument did not exit {ARGPARSE_USAGE_EXIT}"
            + (f" within {REJECT_LIMIT:.0f}s" if refused is None else "")
            + ". A gate that ignores argv cannot tell a renamed flag from a correct one, so a CI "
            "step naming a mode the script no longer has keeps passing"
        )

    # ACCEPT half: a flag it DOES declare must not be refused as a usage error.
    # Without this, a gate that refuses every argument would pass the half above
    # while being unusable — the reject test alone is one-sided.
    # One declared flag, not all of them. The shape being caught is a gate that
    # refuses EVERYTHING, which shows up on any flag. A run that outlives the
    # window has got past its parser, and is interrupted there rather than
    # waited for: several gates here shell out to helm or a registry, and
    # check-controls.py runs every gate twice per control, so waiting would
    # make the floor as slow as the slowest gate.
    if declared:
        flag = min(declared)
        window = max(ACCEPT_WINDOW_FLOOR, ACCEPT_WINDOW_FACTOR * took)
        if run_within(gate, [flag], window) == ARGPARSE_USAGE_EXIT:
            return False, f"it declares {flag} but refuses it as a usage error, so the flag is unreachable"
    return True, ""


# The variables that point git at another repository, index or object store
# than the one its working directory is in.
GIT_LOCATION_VARS = frozenset(
    {"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
     "GIT_ALTERNATE_OBJECT_DIRECTORIES"}
)


def git_env() -> dict[str, str]:
    """This process's environment without GIT_LOCATION_VARS, so git reads the
    repository its working directory is in, as a hook's environment would not."""
    return {name: value for name, value in os.environ.items() if name not in GIT_LOCATION_VARS}


def git(*args: str, cwd: pathlib.Path = ROOT) -> bytes:
    """git's stdout as bytes, run in cwd. `status -z` separates paths with NUL and
    a path is not always text, which _tooling.run_tool's text mode cannot carry."""
    try:
        p = subprocess.run(["git", *args], cwd=cwd, env=git_env(), capture_output=True, timeout=60, check=False)
    except subprocess.TimeoutExpired:
        why = "it did not answer within 60s"
    else:
        if p.returncode == 0:
            return p.stdout
        why = p.stderr.decode(errors="replace").strip()
    print(
        f"check-gates: `git {' '.join(args)}` failed, so whether probing a gate changed the "
        f"working tree cannot be read: {why}",
        file=sys.stderr,
    )
    sys.exit(EXIT_CANNOT_EVALUATE)


def content_digest(path: pathlib.Path) -> str:
    try:
        return hashlib.sha256(path.read_bytes()).hexdigest()
    except OSError:
        return "unreadable"


def porcelain_entries(listing: bytes) -> list[tuple[str, str]]:
    """The (status, path) of each entry in `git status --porcelain=v1 -z` output.

    Either status column can hold a rename or a copy: the index's, for one that
    is staged, or the worktree's, for a file added with --intent-to-add. Either
    way git follows the entry with the path it came from, which is not an entry
    of its own."""
    fields = listing.split(b"\0")
    entries: list[tuple[str, str]] = []
    i = 0
    while i < len(fields):
        field = fields[i]
        i += 1
        if not field:
            continue
        status, path = field[:2].decode(), field[3:].decode(errors="surrogateescape")
        if "R" in status or "C" in status:
            i += 1
        entries.append((status, path))
    return entries


def tree_state(root: pathlib.Path = ROOT) -> dict[str, str]:
    """Every path git reports as changed or untracked in the repository at root,
    with its status and a digest of its content. A gate that changes a clean
    tracked file changes its status; one that rewrites a file already changed or
    untracked changes its digest. Ignored paths are left out, so a gate's
    __pycache__ is not a change."""
    listing = git("status", "--porcelain=v1", "-z", "--untracked-files=all", cwd=root)
    return {path: f"{status} {content_digest(root / path)}" for status, path in porcelain_entries(listing)}


def tree_changes(before: dict[str, str], after: dict[str, str]) -> list[str]:
    return sorted(path for path in before.keys() | after.keys() if before.get(path) != after.get(path))


CHANGED_PATHS = " changed these paths when probed: "


def probe(gate: pathlib.Path) -> list[str]:
    """Every problem probing this gate finds, as messages naming it."""
    problems: list[str] = []
    before = tree_state()
    passed, why = parses_argv_strictly(gate, declared_flags(gate, boolean_only=True))
    if not passed:
        problems.append(
            f"{gate.relative_to(ROOT)} does not parse its arguments strictly: {why}.\n"
            "    Parse with argparse, which refuses an unknown argument for you."
        )
    left = tree_changes(before, tree_state())
    if left:
        problems.append(
            f"{gate.relative_to(ROOT)}{CHANGED_PATHS}{', '.join(left)}.\n"
            "    The probe interrupts a gate that is still running when its window closes, as\n"
            "    Ctrl-C would. A gate that changes files must put them back in a finally block,\n"
            "    which runs on KeyboardInterrupt."
        )
    return problems


def declared_flags(gate: pathlib.Path, boolean_only: bool = False) -> set[str]:
    """Flags this gate actually declares, read from the AST.

    The question is whether a CALL happens, so the view has to be one where text
    that merely mentions the call cannot answer. Regex over raw source cannot
    give that: a docstring containing `add_argument("--ghost")` matches, and a
    gate documenting a mode it does not implement is precisely the case this
    check exists to catch. Blanking comments does not help either — a Python
    docstring is a string literal, not a comment.

    The AST resolves it exactly. A mention inside a docstring is a Str node, not
    a Call, so it cannot be mistaken for a declaration; and the flag name is
    itself a string literal, so a view with string bodies blanked would delete
    the thing being read.
    """
    try:
        tree = ast.parse(gate.read_text(encoding="utf-8"))
    except SyntaxError as e:
        sys.exit(f"check-gates: {gate.name} does not parse, so its flags cannot be read: {e}")
    out: set[str] = set()
    for node in ast.walk(tree):
        if not isinstance(node, ast.Call):
            continue
        fn = node.func
        if not (isinstance(fn, ast.Attribute) and fn.attr == "add_argument"):
            continue
        # A flag taking a VALUE cannot be probed by passing it alone — argparse
        # rightly calls that a usage error, which says nothing about whether the
        # gate parses strictly. Only store_true flags are self-contained enough
        # to use as the accept-half fixture.
        if boolean_only:
            store_true = any(
                kw.arg == "action" and isinstance(kw.value, ast.Constant) and kw.value.value == "store_true"
                for kw in node.keywords
            )
            if not store_true:
                continue
        for arg in node.args:
            if isinstance(arg, ast.Constant) and isinstance(arg.value, str) and arg.value.startswith("--"):
                out.add(arg.value)
    return out


def workflow_invocations() -> list[tuple[str, str, str]]:
    """(workflow, gate, flag) for every flag a workflow passes to a gate."""
    out: list[tuple[str, str, str]] = []
    for wf in sorted(WORKFLOWS.glob("*.y*ml")):
        text = wf.read_text(encoding="utf-8")
        for gate_name, flags in INVOCATION.findall(text):
            for flag in FLAG.findall(flags):
                out.append((wf.name, gate_name, flag))
    return out


def self_test() -> int:
    """Try to fool the probe. A probe nobody has attacked is one being trusted."""
    ok = True
    tmp = SCRIPTS / "_check-gates-selftest-tmp.py"

    def try_gate(body: str, declared: set[str]) -> bool:
        tmp.write_text(body, encoding="utf-8")
        try:
            passed, _ = parses_argv_strictly(tmp, declared)
            return passed
        finally:
            tmp.unlink(missing_ok=True)

    # A gate that does nothing but CLAIM to reject. This is the exact shape that
    # defeated the previous stdout-reading form of the probe.
    if try_gate(
        "#!/usr/bin/env python3\nimport sys\nprint('unrecognized argument', file=sys.stderr)\nsys.exit(1)\n",
        set(),
    ):
        print("self-test: a gate that only CLAIMS to reject was reported as strict", file=sys.stderr)
        ok = False

    # A gate that refuses everything, including flags it declares. Passes the
    # reject half and must fail the accept half.
    if try_gate("#!/usr/bin/env python3\nimport sys\nsys.exit(2)\n", {"--list"}):
        print("self-test: a gate that refuses its own declared flag was reported as strict", file=sys.stderr)
        ok = False

    # A gate that accepts everything.
    if try_gate("#!/usr/bin/env python3\nimport sys\nsys.exit(0)\n", set()):
        print("self-test: a gate that ignores argv was reported as strict", file=sys.stderr)
        ok = False

    # A genuinely strict gate must pass, or the probe rejects everything and the
    # floor is vacuous in the other direction.
    if not try_gate(
        "#!/usr/bin/env python3\nimport argparse\nap = argparse.ArgumentParser()\n"
        "ap.add_argument('--list', action='store_true')\nap.parse_args()\n",
        {"--list"},
    ):
        print("self-test: a genuinely strict gate was rejected", file=sys.stderr)
        ok = False

    # A strict gate still working when its window closes, the shape of every gate
    # that shells out to helm, go or a registry. It must pass, be stopped at its
    # window rather than waited for, and be stopped in a way its finally block
    # hears: check-controls.py puts back the files it mutates in one.
    #
    # It runs with SIGINT ignored here, as it is for a background job of a
    # non-interactive shell: a gate inheriting that would ignore the interrupt
    # too, unless the probe resets it in the child.
    outlives = REJECT_LIMIT + 60
    mark = SCRIPTS / "_check-gates-selftest-mark"
    mark.unlink(missing_ok=True)
    previous = signal.signal(signal.SIGINT, signal.SIG_IGN)
    started = time.monotonic()
    try:
        passed = try_gate(
            "#!/usr/bin/env python3\nimport argparse, pathlib, time\nap = argparse.ArgumentParser()\n"
            "ap.add_argument('--list', action='store_true')\nap.parse_args()\n"
            f"try:\n    time.sleep({outlives:.0f})\n"
            f"finally:\n    pathlib.Path({str(mark)!r}).write_text('cleaned up')\n",
            {"--list"},
        )
    finally:
        signal.signal(signal.SIGINT, previous)
    took = time.monotonic() - started
    cleaned = mark.is_file()
    mark.unlink(missing_ok=True)
    if not passed:
        print("self-test: a strict gate still working when its window closed was rejected", file=sys.stderr)
        ok = False
    # The window is the floor here, since the fixture refuses NONSENSE at once.
    # Three floors is a margin for a slow runner, and far short of the grace a
    # gate that ignored the interrupt would be given.
    if took >= 3 * ACCEPT_WINDOW_FLOOR:
        print(f"self-test: the probe took {took:.0f}s to stop a gate past its {ACCEPT_WINDOW_FLOOR:.0f}s window", file=sys.stderr)
        ok = False
    if not cleaned:
        print("self-test: an interrupted gate's finally block did not run", file=sys.stderr)
        ok = False

    # A gate that, when interrupted, leaves a new file behind and rewrites a file
    # that was untracked before the probe began (its own source). The probe must
    # name both: the first changes what git lists, the second only what a listed
    # file holds.
    debris = SCRIPTS / "_check-gates-selftest-debris"
    debris.unlink(missing_ok=True)
    tmp.write_text(
        "#!/usr/bin/env python3\nimport argparse, pathlib, time\nap = argparse.ArgumentParser()\n"
        "ap.add_argument('--list', action='store_true')\nap.parse_args()\n"
        f"try:\n    time.sleep({outlives:.0f})\n"
        f"finally:\n    pathlib.Path({str(debris)!r}).write_text('left behind')\n"
        "    me = pathlib.Path(__file__)\n    me.write_text(me.read_text() + '# rewritten\\n')\n",
        encoding="utf-8",
    )
    try:
        problems = probe(tmp)
    finally:
        tmp.unlink(missing_ok=True)
        debris.unlink(missing_ok=True)
    # The paths the message lists, not the whole message, which opens with the
    # gate's own name.
    listed = [
        path
        for problem in problems
        if CHANGED_PATHS in problem
        for path in problem.split(CHANGED_PATHS, 1)[1].split(".\n", 1)[0].split(", ")
    ]
    if str(debris.relative_to(ROOT)) not in listed:
        print("self-test: a gate that left a file behind when interrupted was not reported", file=sys.stderr)
        ok = False
    if str(tmp.relative_to(ROOT)) not in listed:
        print("self-test: a gate that rewrote an untracked file when interrupted was not reported", file=sys.stderr)
        ok = False

    # A staged rename, a rename in the worktree's column as git reports one for
    # a file added with --intent-to-add, a staged copy, a modified file and an
    # untracked file. Each source path follows its entry and is not an entry
    # itself. The copy's source starts with R, so a parser that reads it as an
    # entry also takes its R for a rename and swallows the entry after it.
    listing = b"R  moved\0was-moved\0 R added\0was-added\0C  copied\0README.md\0 M kept\0?? untracked\0"
    read = [path for _, path in porcelain_entries(listing)]
    if read != ["moved", "added", "copied", "kept", "untracked"]:
        print(f"self-test: git's porcelain listing was read as {read}, not as its five entries", file=sys.stderr)
        ok = False

    # The same shapes from git itself, read by tree_state: a repository holding
    # a staged rename, a worktree rename and an untracked file.
    with tempfile.TemporaryDirectory() as scratch:
        repo = pathlib.Path(scratch)

        def fixture_git(*args: str) -> None:
            subprocess.run(["git", *args], cwd=repo, env=git_env(), capture_output=True, timeout=60, check=True)

        try:
            fixture_git("init", "-q")
            fixture_git("config", "status.renames", "true")
            (repo / "was-moved").write_text("moved\n")
            (repo / "was-added").write_text("added\n")
            fixture_git("add", ".")
            fixture_git(
                "-c", "user.name=check-gates", "-c", "user.email=check-gates@example.invalid",
                "-c", "commit.gpgsign=false", "commit", "--no-verify", "-q", "-m", "fixture",
            )
            fixture_git("mv", "was-moved", "moved")
            (repo / "was-added").rename(repo / "added")
            fixture_git("add", "-N", "added")
            (repo / "untracked").write_text("untracked\n")
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as err:
            print(f"self-test: could not build its git fixture: {err}", file=sys.stderr)
            return EXIT_CANNOT_EVALUATE
        state = sorted(tree_state(repo))
    if state != ["added", "moved", "untracked"]:
        print(f"self-test: tree_state read a repository holding two renames and an untracked file as {state}", file=sys.stderr)
        ok = False

    if not ok:
        return 1
    print(
        "✓ check-gates self-test: the probe reads exit status only, cannot be satisfied by a gate that "
        "merely claims to reject, stops a gate still working at its window with an interrupt its "
        "finally block runs on, even when started with SIGINT ignored, names every file an "
        "interrupted gate creates or rewrites, and reads a rename or copy in either status column as one path"
    )
    return 0


def stop(signum: int, frame: object) -> None:
    raise KeyboardInterrupt


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--list", action="store_true", help="print every gate and the flags CI passes it")
    ap.add_argument("--self-test", action="store_true", help="prove this script's own probes can fail")
    args = ap.parse_args()

    require_binary("git", "read whether probing a gate left the working tree changed")

    # SIGTERM stops this script the way Ctrl-C does. The gate being probed leads
    # its own process group, so a signal sent to this script's group, as
    # timeout(1) and a cancelled CI job send, does not reach it; raised here, it
    # unwinds through run_within, which interrupts the gate before this script
    # exits.
    signal.signal(signal.SIGTERM, stop)

    if args.self_test:
        return self_test()

    found = gates()
    invocations = workflow_invocations()
    if len(invocations) < MIN_CI_INVOCATIONS:
        print(
            f"check-gates: found {len(invocations)} CI invocation(s) of a gate, fewer than the "
            f"{MIN_CI_INVOCATIONS} this repository is known to wire. The gate scripts are present "
            "in any tree holding this file, so without the workflows this check probes argument "
            "handling and proves nothing about the repository.",
            file=sys.stderr,
        )
        return 1
    failures: list[str] = []

    for gate in found:
        failures.extend(probe(gate))

    by_gate: dict[str, set[str]] = {}
    for _wf, gate_name, flag in invocations:
        by_gate.setdefault(gate_name, set()).add(flag)

    for wf, gate_name, flag in invocations:
        gate = SCRIPTS / gate_name
        if not gate.is_file():
            failures.append(f"{wf} invokes scripts/{gate_name}, which does not exist")
            continue
        if flag not in declared_flags(gate):
            failures.append(
                f"{wf} passes {flag} to scripts/{gate_name}, which declares no such flag.\n"
                "    The workflow names a mode the script does not have; the step runs and exits 0,\n"
                "    and the reader believes the named mode is what ran."
            )

    if args.list:
        for gate in found:
            flags = sorted(by_gate.get(gate.name, set()))
            print(f"  {gate.name}: CI passes {', '.join(flags) if flags else '(no flags)'}")

    if failures:
        print(f"\n{len(failures)} gate problem(s):\n", file=sys.stderr)
        for f in failures:
            print(f"  - {f}", file=sys.stderr)
        return 1

    print(
        f"✓ {len(found)} gates probed: each refuses an unrecognized argument and accepts a flag it "
        f"declares, observed from exit status alone, and leaves every path git reports as it found it. "
        f"Every flag {len(invocations)} CI invocations pass is declared.\n"
        f"  NOT probed: {SELF} (probing it from itself recurses); flags taking a VALUE "
        f"(bare, they are a usage error whatever the gate does); a declared flag refused after "
        f"its window (argparse refuses at parse time)."
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
