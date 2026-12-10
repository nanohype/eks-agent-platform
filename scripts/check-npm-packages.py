#!/usr/bin/env python3
"""Every public workspace package is this repository's to publish, and names it and the npm registry.

The SDK packages publish from .github/workflows/release.yaml on an sdk-v tag,
after the merge. The publish takes every public workspace member, whatever it
is named, and three parts of each package.json decide what it does:

  name            What the package goes out as. A member named outside
                  @nanohype/eks-agent-* would publish under a name this
                  repository does not release, on NPM_TOKEN when no trusted
                  publisher names it: a credential that can publish under the
                  org scope.

  repository      The registry checks a package's provenance statement against
                  its repository field, and refuses the publish when the field
                  names another repository or none. The job publishes with
                  provenance whichever credential it uses, so a public package
                  without the field cannot publish from there at all.

  publishConfig   Without a registry here, the publish goes wherever the
                  publishing machine's npm configuration points: an
                  `@nanohype:registry` entry sends every @nanohype package
                  elsewhere, these among them, and trusted publishing and
                  provenance are the npm registry's. pnpm also reads a
                  `@<scope>:registry` key in publishConfig, ahead of
                  publishConfig.registry, so that key is held to npm too.

Neither shows anywhere else on a pull request: the build, the tests and the
`changeset version` rehearsal pass either way, and nothing publishes until a
tag.

So for every package.json pnpm reads as a workspace member and that is not
private (by the truthiness changesets applies), this requires:
  * name to be @nanohype/eks-agent-<name>, its name lowercase letters and
    digits in words joined by single hyphens;
  * repository to be an object whose url is the root package.json's, which
    names a repository on github.com, and whose directory is the package's own
    directory, so the registry links the package to its own source. In a
    GitHub workflow the root's repository must be the one the workflow runs in,
    $GITHUB_REPOSITORY, because that is the repository a provenance statement
    from release.yaml names; a root naming any other would hold every package to
    a repository the registry refuses;
  * publishConfig.registry, and any `@<scope>:registry` key beside it, to be
    https://registry.npmjs.org/.

pnpm lists the members from pnpm-workspace.yaml, the file changeset publish
reads them from too. A workspace in which it finds no public package is a
broken read rather than a clean one, because the sdk-v publish exists to
publish them.

    scripts/check-npm-packages.py [--list] [--self-test]
"""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import os
import pathlib
import re
import sys
from collections.abc import Callable, Mapping

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import EXIT_CANNOT_EVALUATE, require_binary, run_tool

ROOT = pathlib.Path(__file__).resolve().parent.parent
NPM_REGISTRY = "https://registry.npmjs.org/"
# A repository on github.com, the host a provenance statement from
# release.yaml names. The name's character class admits the `.git` suffix
# package.json conventionally carries.
GITHUB_REPOSITORY = re.compile(r"^https://github\.com/[\w.-]+/[\w.-]+$")
# A publishConfig key that names the registry for one scope.
SCOPED_REGISTRY = re.compile(r"^@[^/:]+:registry$")
# The names this repository releases, and so the only ones a public member may carry.
PACKAGE_NAME = re.compile(r"@nanohype/eks-agent-[a-z0-9]+(?:-[a-z0-9]+)*")


def manifest(directory: pathlib.Path) -> dict:
    path = ROOT / directory / "package.json"
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as e:
        print(f"check-npm-packages: could not read {path.relative_to(ROOT)}: {e}", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    if not isinstance(data, dict):
        print(f"check-npm-packages: {path.relative_to(ROOT)} is not a JSON object", file=sys.stderr)
        sys.exit(EXIT_CANNOT_EVALUATE)
    return data


def repository_url(root: dict) -> str | None:
    """The github.com repository the root package.json names, or None."""
    repository = root.get("repository")
    url = repository.get("url") if isinstance(repository, dict) else None
    return url if isinstance(url, str) and GITHUB_REPOSITORY.match(url) else None


def workflow_mismatch(repository: str, environ: Mapping[str, str]) -> str | None:
    """Why the root's repository is not the one this workflow runs in, or None.

    Outside a workflow GITHUB_REPOSITORY is unset, and the root package.json is
    all there is to hold the packages to. The root's url may carry `.git`; its
    owner and name must be spelled as the workflow names them, letter case
    included, because the registry compares the url against the provenance
    statement's and nothing here can show it ignores case.
    """
    running = environ.get("GITHUB_REPOSITORY", "").strip()
    if not running:
        return None
    named = repository.removeprefix("https://github.com/").removesuffix(".git")
    if named == running:
        return None
    return (
        f"the root package.json names {repository}, but this workflow runs in {running}, the "
        "repository a provenance statement from release.yaml names"
    )


def members() -> list[pathlib.Path]:
    """Each workspace member's directory, relative to the repository, as pnpm lists them."""
    r = run_tool(["pnpm", "ls", "--recursive", "--depth", "-1", "--json"], timeout=120, cwd=ROOT)
    try:
        listed = json.loads(r.stdout) if r.returncode == 0 else None
    except json.JSONDecodeError:
        listed = None
    if not isinstance(listed, list) or not listed:
        print(
            f"check-npm-packages: `pnpm ls --recursive` listed no workspace (exit {r.returncode}), so "
            "which packages publish is unknown. Nothing was checked.\n"
            f"  stdout: {r.stdout.strip()[:300]}\n  stderr: {r.stderr.strip()[:300]}",
            file=sys.stderr,
        )
        sys.exit(EXIT_CANNOT_EVALUATE)
    root = ROOT.resolve()
    dirs: list[pathlib.Path] = []
    for pkg in listed:
        try:
            dirs.append(pathlib.Path(pkg["path"]).resolve().relative_to(root))
        except (KeyError, TypeError, ValueError):
            print(f"check-npm-packages: pnpm listed a package outside this tree: {pkg!r}", file=sys.stderr)
            sys.exit(EXIT_CANNOT_EVALUATE)
    return dirs


def problems(directory: pathlib.Path, pkg: dict, repository: str) -> list[str]:
    """How this package departs from what release.yaml's publish relies on, or nothing."""
    found: list[str] = []
    name = pkg.get("name")
    if not isinstance(name, str) or not PACKAGE_NAME.fullmatch(name):
        found.append(
            f"name is {name!r}, not @nanohype/eks-agent-<name>; the publish takes every public "
            "member, so it would go out under that name"
        )
    named = pkg.get("repository")
    if not isinstance(named, dict):
        found.append(
            f"repository is {named!r}, not an object naming its url and directory; the registry "
            "checks provenance against repository.url"
        )
    else:
        if named.get("url") != repository:
            found.append(f"repository.url is {named.get('url')!r}, not {repository!r}")
        if named.get("directory") != directory.as_posix():
            found.append(f"repository.directory is {named.get('directory')!r}, not {directory.as_posix()!r}")
    config = pkg.get("publishConfig")
    config = config if isinstance(config, dict) else {}
    if config.get("registry") != NPM_REGISTRY:
        found.append(f"publishConfig.registry is {config.get('registry')!r}, not {NPM_REGISTRY!r}")
    for key in sorted(k for k in config if SCOPED_REGISTRY.match(k)):
        if config[key] != NPM_REGISTRY:
            found.append(f"publishConfig[{key!r}] is {config[key]!r}, and pnpm publishes there ahead of publishConfig.registry")
    return found


def judge(entries: list[tuple[pathlib.Path, dict]], repository: str, show: bool) -> int:
    """The verdict on the workspace members' manifests: 0, 1, or 3 when no
    member is public."""
    public: list[str] = []
    private: list[str] = []
    failed: list[tuple[str, list[str]]] = []
    for directory, pkg in entries:
        name = f"{pkg.get('name', '<unnamed>')} ({directory.as_posix()})"
        # changeset publish treats a package as private by truthiness, so a
        # string "true" is private here as it is there.
        if pkg.get("private"):
            private.append(name)
            continue
        public.append(name)
        found = problems(directory, pkg, repository)
        if found:
            failed.append((name, found))
        if show:
            print(f"{'FAIL' if found else 'ok  '}  {name}")
    if show:
        for name in private:
            print(f"skip  {name}, private")

    if not public:
        print(
            "check-npm-packages: pnpm lists no public workspace package, and the sdk-v publish "
            "exists to publish them. That is a broken read, not a clean workspace.",
            file=sys.stderr,
        )
        return EXIT_CANNOT_EVALUATE

    if failed:
        print()
        print("these public packages depart from what release.yaml's publish relies on:")
        for name, found in failed:
            print(f"  {name}")
            for why in found:
                print(f"    {why}")
        return 1

    print(
        f"✓ {len(public)} public workspace package(s), each named @nanohype/eks-agent-*, name "
        f"{repository} and publish to {NPM_REGISTRY} ({len(private)} private, not published)"
    )
    return 0


def self_test() -> int:
    """The rules against fixed manifests, so a check that stops comparing a
    field fails here rather than on a tree that happens to carry the shape."""
    repo = "https://github.com/o/r.git"
    good = {
        "name": "@nanohype/eks-agent-good",
        "repository": {"type": "git", "url": repo, "directory": "packages/good"},
        "publishConfig": {"access": "public", "registry": NPM_REGISTRY},
    }

    def variant(**changes: object) -> dict:
        """good with each `section__field` (or whole `section`) replaced."""
        pkg = json.loads(json.dumps(good))
        for key, value in changes.items():
            section, _, field = key.partition("__")
            if field:
                pkg[section][field] = value
            else:
                pkg[section] = value
        return pkg

    failures: list[str] = []
    cases: list[tuple[str, dict, bool]] = [
        ("a conforming package", good, True),
        ("a hyphenated name", variant(name="@nanohype/eks-agent-eval-runner"), True),
        ("no name", variant(name=None), False),
        ("another scope's name", variant(name="@eks-agent/core"), False),
        ("an unscoped name", variant(name="eks-agent-core"), False),
        ("another name in the scope", variant(name="@nanohype/core"), False),
        ("the prefix alone", variant(name="@nanohype/eks-agent-"), False),
        ("a doubled hyphen", variant(name="@nanohype/eks-agent--core"), False),
        ("an upper-case name", variant(name="@nanohype/eks-agent-Core"), False),
        ("a trailing hyphen", variant(name="@nanohype/eks-agent-core-"), False),
        ("a trailing newline", variant(name="@nanohype/eks-agent-core\n"), False),
        ("another repository", variant(repository__url="https://github.com/o/other.git"), False),
        ("a git+https spelling", variant(repository__url="git+" + repo), False),
        ("no directory", variant(repository={"type": "git", "url": repo}), False),
        ("another directory", variant(repository__directory="packages/other"), False),
        ("a string shorthand", variant(repository="github:o/r"), False),
        ("no registry", variant(publishConfig={"access": "public"}), False),
        ("another registry", variant(publishConfig__registry="https://npm.pkg.github.com/"), False),
        ("a scoped registry elsewhere", variant(publishConfig={**good["publishConfig"], "@s:registry": "https://npm.pkg.github.com/"}), False),
        ("a scoped registry at npm", variant(publishConfig={**good["publishConfig"], "@s:registry": NPM_REGISTRY}), True),
    ]
    for what, pkg, ok in cases:
        found = problems(pathlib.Path("packages/good"), pkg, repo)
        if bool(found) == ok:
            failures.append(f"{what}: {'refused' if found else 'passed'} ({found})")

    for url, ok in [(repo, True), ("https://github.com/o/r", True), ("https://gitlab.com/o/r.git", False),
                    ("git+https://github.com/o/r.git", False), ("https://github.com/o", False)]:
        if (repository_url({"repository": {"url": url}}) is not None) != ok:
            failures.append(f"the root repository {url!r} was {'refused' if ok else 'accepted'}")

    for what, env, want in [
        ("outside a workflow", {}, False),
        ("in this repository's workflow", {"GITHUB_REPOSITORY": "o/r"}, False),
        ("in its workflow, named in another case", {"GITHUB_REPOSITORY": "O/R"}, True),
        ("in another repository's workflow", {"GITHUB_REPOSITORY": "o/other"}, True),
    ]:
        if (workflow_mismatch(repo, env) is not None) != want:
            failures.append(f"the root's repository {what}: {'refused' if not want else 'accepted'}")

    sink = io.StringIO()
    members_of = [(pathlib.Path("packages/good"), good)]
    for what, root, env, want in [
        ("a root in its own workflow", {"repository": {"url": repo}}, {"GITHUB_REPOSITORY": "o/r"}, 0),
        ("a root in another repository's workflow", {"repository": {"url": repo}},
         {"GITHUB_REPOSITORY": "o/other"}, 1),
        ("a root naming no repository", {}, {"GITHUB_REPOSITORY": "o/r"}, EXIT_CANNOT_EVALUATE),
    ]:
        with contextlib.redirect_stdout(sink), contextlib.redirect_stderr(sink):
            got = run(root, env, lambda: members_of, show=False)
        if got != want:
            failures.append(f"the whole check, {what}: exit {got}, want {want}")

    for what, entries, want in [
        ("a public package that conforms", [(pathlib.Path("packages/good"), good)], 0),
        ("a public example that does not", [(pathlib.Path("packages/good"), good),
                                            (pathlib.Path("examples/x"), {"name": "x"})], 1),
        ("only private packages", [(pathlib.Path("."), {"name": "root", "private": True})], EXIT_CANNOT_EVALUATE),
        ('a string "true" private', [(pathlib.Path("packages/good"), good),
                                     (pathlib.Path("examples/x"), {"name": "x", "private": "true"})], 0),
    ]:
        with contextlib.redirect_stdout(sink), contextlib.redirect_stderr(sink):
            got = judge(entries, repo, show=False)
        if got != want:
            failures.append(f"{what}: exit {got}, want {want}")

    if failures:
        print(f"{len(failures)} self-test failure(s):", file=sys.stderr)
        for f in failures:
            print(f"  - {f}", file=sys.stderr)
        return 1
    print(f"✓ check-npm-packages self-test: {len(cases)} manifests judged field by field, names among them, the root "
          "repository's form and its match with the workflow's, the whole check from the root in and "
          "out of its workflow, and the workspace verdict for a public, a failing, a private-only "
          "and a string-private workspace")
    return 0


def run(
    root: dict,
    environ: Mapping[str, str],
    entries: Callable[[], list[tuple[pathlib.Path, dict]]],
    show: bool,
) -> int:
    """The verdict: the root's repository read, held to the workflow's, and the
    workspace members' manifests held to it."""
    repository = repository_url(root)
    if repository is None:
        print(
            "check-npm-packages: the root package.json names no github.com repository in "
            "repository.url, so there is nothing to hold the packages to. Nothing was checked.",
            file=sys.stderr,
        )
        return EXIT_CANNOT_EVALUATE
    mismatch = workflow_mismatch(repository, environ)
    if mismatch is not None:
        print(f"check-npm-packages: {mismatch}. Every package is held to the root's, so none would "
              "publish.", file=sys.stderr)
        return 1
    return judge(entries(), repository, show=show)


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--list", action="store_true", help="print every workspace package examined")
    ap.add_argument("--self-test", action="store_true", help="judge fixed manifests against the rules")
    args = ap.parse_args()
    if args.self_test:
        return self_test()
    require_binary("pnpm", "list the workspace packages the SDK publish reads")
    return run(
        manifest(pathlib.Path(".")),
        os.environ,
        lambda: [(d, manifest(d)) for d in members()],
        show=args.list,
    )


if __name__ == "__main__":
    sys.exit(main())
