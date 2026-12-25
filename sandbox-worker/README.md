# sandbox-worker

Container image for the Managed Agents **self-hosted sandbox** worker.

It runs Anthropic's `ant beta:worker` process, which claims sessions from a
`self_hosted` environment's work queue and executes the agent's tool calls
(`bash`, `read`, `write`, `edit`, `glob`, `grep`) inside the container — agent
code and its filesystem stay inside the cluster.

`ANTHROPIC_ENVIRONMENT_ID` and `ANTHROPIC_ENVIRONMENT_KEY` are supplied at
runtime by the workload that schedules the worker, not baked into the image.

Published to `ghcr.io/nanohype/eks-agent-platform/sandbox-worker` on
`sandbox-worker-v*` tags — see [`.github/workflows/release.yaml`](../.github/workflows/release.yaml).
Each platform is held to [`.github/actions/image-scan`](../.github/actions/image-scan/action.yml)
on every pull request that changes this directory and before a release tags or
signs it. A fixed CRITICAL the image ships knowingly would be listed, with the
reason and an expiry, in [`.trivyignore.yaml`](.trivyignore.yaml), which lists
none.

## How `ant` is built

The [`Dockerfile`](Dockerfile) compiles `ant` from the
[anthropic-cli](https://github.com/anthropics/anthropic-cli) release tag, because
upstream's own release binary links a grpc-gateway with a fixed CRITICAL,
CVE-2026-37236. Three build arguments decide what is compiled:

- `ANT_VERSION`, the release. Renovate proposes it.
- `ANT_COMMIT`, the commit that release's tag names. It moves by hand, after
  reading the release, and the build fails while the two disagree.
- `GRPC_GATEWAY_VERSION`, the grpc-gateway raised over the one the release asks
  for. Once a release asks for that version or a later one the build fails, and
  the override is deleted.
