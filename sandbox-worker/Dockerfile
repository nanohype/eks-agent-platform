# syntax=docker/dockerfile:1

# Self-hosted sandbox worker for Managed Agents.
#
# Runs `ant beta:worker`, which claims sessions from a `self_hosted`
# environment's work queue and executes the agent's tool calls inside this
# container — agent code and its filesystem stay inside the cluster. The
# workload that schedules it supplies `ANTHROPIC_ENVIRONMENT_ID` and
# `ANTHROPIC_ENVIRONMENT_KEY`; they are not baked into the image.

# The `ant` CLI is compiled here from its release tag rather than installed as
# upstream's release binary, because that binary links a grpc-gateway carrying a
# fixed CRITICAL (see GRPC_GATEWAY_VERSION). Only the binary leaves this stage.
#
# Both base images are pinned to their multi-arch manifest-list digests, not just
# the tag — buildx still picks the right per-platform manifest, but the bytes are
# fixed. Refresh one with `docker buildx imagetools inspect <image>:<tag>`.
#
# The builder runs on the build host and cross-compiles, so neither platform
# compiles under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS ant

# The release and the commit its tag names. A tag can be moved and a commit id
# cannot, so the build fails when the two disagree. ANT_COMMIT moves by hand with
# ANT_VERSION, after reading the release:
#   git ls-remote https://github.com/anthropics/anthropic-cli refs/tags/v<version>
ARG ANT_VERSION=2.23.0
ARG ANT_COMMIT=4f587020835e2d48fa38041b3c78259ee2e3e5c7
WORKDIR /src
RUN set -eux; \
    git init -q .; \
    git fetch -q --depth 1 https://github.com/anthropics/anthropic-cli.git \
      "refs/tags/v${ANT_VERSION}:refs/tags/v${ANT_VERSION}"; \
    have="$(git rev-parse "refs/tags/v${ANT_VERSION}^{commit}")"; \
    if [ "${have}" != "${ANT_COMMIT}" ]; then \
      echo "tag v${ANT_VERSION} is commit ${have}, not ANT_COMMIT ${ANT_COMMIT}: read the release, then set both" >&2; \
      exit 1; \
    fi; \
    git checkout -q "${ANT_COMMIT}"

# CVE-2026-37236: grpc-gateway/v2 before 2.29.0 lets an X-HTTP-Method-Override
# header bypass access control. `ant` pulls it in through its OpenTelemetry
# exporter. `go get` checks the module against the Go checksum database and raises
# only what this version itself requires; -mod=readonly holds the build to that.
#
# An `ant` release that already asks for this version or a later one fails the
# build here: the override would hold the module back, so delete this block.
ARG GRPC_GATEWAY_VERSION=v2.29.0
RUN set -eux; \
    module=github.com/grpc-ecosystem/grpc-gateway/v2; \
    have="$(go list -m -f '{{.Version}}' "${module}")"; \
    if [ "$(printf '%s\n' "${have}" "${GRPC_GATEWAY_VERSION}" | sort -V | tail -n 1)" = "${have}" ]; then \
      echo "ant ${ANT_VERSION} already requires ${module} ${have}: delete the GRPC_GATEWAY_VERSION override" >&2; \
      exit 1; \
    fi; \
    go get "${module}@${GRPC_GATEWAY_VERSION}"

# TARGETOS and TARGETARCH are filled in per platform by buildx and declared
# without defaults: a default shadows buildx's value and puts one architecture's
# binary in the other's image. The tags and linker flags are the ones upstream's
# .goreleaser.yml builds its Linux binaries with. -trimpath and the pinned Go
# image make the same inputs give the same bytes.
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -mod=readonly -trimpath -tags=urfave_cli_no_template,grpcnotrace \
      -ldflags="-s -w" -o /out/ant ./cmd/ant

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# The agent's tool calls run in this container, so it carries a real
# userland — bash at /bin/bash (required by `ant`), git, and TLS roots
# for egress to api.anthropic.com.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl git \
    && rm -rf /var/lib/apt/lists/*

# The Anthropic `ant` CLI — the worker process itself. Running it here proves the
# binary is this platform's.
COPY --from=ant /out/ant /usr/local/bin/ant
RUN ant --version

# Unprivileged user; /workspace is the tool-execution working directory.
RUN useradd --create-home --uid 1000 --shell /bin/bash worker \
    && mkdir -p /workspace \
    && chown worker:worker /workspace
USER worker
WORKDIR /workspace

# Probes are owned by the Kubernetes workload, not Docker.
HEALTHCHECK NONE

ENTRYPOINT ["ant"]
CMD ["beta:worker", "poll"]
