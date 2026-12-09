# Changesets

This repo uses [changesets](https://github.com/changesets/changesets) to manage versioning + the CHANGELOG for the `@nanohype/eks-agent-*` npm packages.

## When to add a changeset

Add a changeset for any PR that touches a published package (`packages/core`, `packages/pricing`, `packages/client`). No check enforces it. The release workflow's `sdk-npm` job runs `pnpm changeset publish` on an `sdk-v*` tag, which publishes each package whose version is not on npm yet. A change with no changeset bumps no version and writes no changelog entry, so it reaches npm only when another changeset releases its package, and no release note mentions it.

Skip the changeset for PRs that only touch:

- `operators/` (Go module — released via image tags, not npm)
- `charts/` (Helm — released via OCI tags)
- `terraform/`, `docs/`, `examples/`
- Pure infra changes (workflows, hooks, configs)

## How

```bash
pnpm changeset
```

Walk the prompts. Pick package(s) affected; pick version bump (`major` for breaking changes, `minor` for new features, `patch` for fixes); write the changelog entry as if it were a release note. The CLI writes a markdown file in this directory; commit it as part of your PR.

While the packages are below 1.0.0, a breaking change takes `minor`. Semver treats 0.y.z as initial development, in which anything may change, and a `major` would release them at 1.0.0, which declares a stable API. Open a breaking change's entry with **Breaking:** and give it a changeset of its own, so its changelog bullet leads with the break.

## Linked packages

The three published `@nanohype/eks-agent-*` packages, `core`, `pricing` and `client`, are **linked** in `config.json`. Those released together take one version: the highest version any of the three holds, raised by the highest bump any released one carries. A linked package that is not being released keeps its version. `pricing` and `client` depend on `core`, so versions that move together tell consumers which releases belong together.

## Commit-type convention

Commit types like `feat:` and `fix:` do **not** auto-generate changesets — that's deliberate. Conventional-commits drives the commit-message gate (commitlint), changesets drives the release-bump gate. Both are required because they answer different questions: commitlint says "is this commit's intent legible?"; changesets says "what version should we ship?".

`harden:` commits typically touch infra/security and don't need a changeset, but if a `harden:` commit happens to touch a published package (e.g., adding a security-related option to `@nanohype/eks-agent-client`), include a changeset.
