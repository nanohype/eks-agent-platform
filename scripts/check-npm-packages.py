#!/usr/bin/env python3
"""Every public workspace package names this repository and publishes to npm.

The SDK packages publish from .github/workflows/release.yaml on an sdk-v tag,
after the merge, and two fields in each package.json decide whether that
publish can succeed:

  repository      The registry checks a package's provenance statement against
                  its repository field, and refuses the publish when the field
                  names another repository or none. The job publishes with
                  provenance whichever credential it uses, so a public package
                  without the field cannot publish from there at all.

  publishConfig.registry
                  Without it, the publish goes wherever the publishing
                  machine's npm configuration points. A scoped registry entry
                  sends @eks-agent/* elsewhere, and trusted publishing and
                  provenance are the npm registry's.

Neither shows on a pull request: the build, the tests and the `changeset
version` rehearsal pass either way, and nothing publishes until a tag.

So for every package.json pnpm reads as a workspace member and that is not
`"private": true`, this requires:
  * repository.url to be the root package.json's, which names a repository on
    github.com, and repository.directory to be the package's own directory;
  * publishConfig.registry to be https://registry.npmjs.org/.

pnpm decides which packages are members, as it does for the publish. A
workspace in which it finds no public package is a broken read rather than a
clean one, because the sdk-v publish exists to publish them.

    scripts/check-npm-packages.py [--list]
"""

from __future__ import annotations

import argparse
import json
import pathlib
import re
import sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from _tooling import EXIT_CANNOT_EVALUATE, require_binary, run_tool

ROOT = pathlib.Path(__file__).resolve().parent.parent
NPM_REGISTRY = "https://registry.npmjs.org/"
# A repository on github.com, the host a provenance statement from
# release.yaml names. The name's character class admits the `.git` suffix
# package.json conventionally carries.
GITHUB_REPOSITORY = re.compile(r"^https://github\.com/[\w.-]+/[\w.-]+$")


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


def this_repository() -> str:
    """The repository the root package.json names, which every package must name too."""
    repository = manifest(pathlib.Path(".")).get("repository")
    url = repository.get("url") if isinstance(repository, dict) else None
    if not isinstance(url, str) or not GITHUB_REPOSITORY.match(url):
        print(
            "check-npm-packages: the root package.json names no github.com repository in "
            f"repository.url ({url!r}), so there is nothing to hold the packages to. Nothing was "
            "checked.",
            file=sys.stderr,
        )
        sys.exit(EXIT_CANNOT_EVALUATE)
    return url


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
    """What stops this package publishing from release.yaml, or nothing."""
    found: list[str] = []
    named = pkg.get("repository")
    if not isinstance(named, dict):
        found.append(f"names no repository ({named!r}), so the registry refuses its provenance")
    else:
        if named.get("url") != repository:
            found.append(f"repository.url is {named.get('url')!r}, not {repository!r}")
        if named.get("directory") != directory.as_posix():
            found.append(f"repository.directory is {named.get('directory')!r}, not {directory.as_posix()!r}")
    config = pkg.get("publishConfig")
    registry = config.get("registry") if isinstance(config, dict) else None
    if registry != NPM_REGISTRY:
        found.append(f"publishConfig.registry is {registry!r}, not {NPM_REGISTRY!r}")
    return found


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--list", action="store_true", help="print every workspace package examined")
    args = ap.parse_args()
    require_binary("pnpm", "list the workspace packages the SDK publish reads")

    repository = this_repository()
    public: list[str] = []
    private: list[str] = []
    failed: list[tuple[str, list[str]]] = []
    for directory in members():
        pkg = manifest(directory)
        name = f"{pkg.get('name', '<unnamed>')} ({directory.as_posix()})"
        if pkg.get("private") is True:
            private.append(name)
            continue
        public.append(name)
        found = problems(directory, pkg, repository)
        if found:
            failed.append((name, found))
        if args.list:
            print(f"{'FAIL' if found else 'ok  '}  {name}")
    if args.list:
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
        print("these public packages cannot publish from release.yaml as they stand:")
        for name, found in failed:
            print(f"  {name}")
            for why in found:
                print(f"    {why}")
        return 1

    print(
        f"✓ {len(public)} public workspace package(s) name {repository} and publish to "
        f"{NPM_REGISTRY} ({len(private)} private, not published)"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
