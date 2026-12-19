# syntax=docker/dockerfile:1
# SPDX-License-Identifier: AGPL-3.0-only
#
# The builder pod image (WP-05): Node.js 24 with corepack (npm, pnpm, Yarn),
# ployd-sync built from crates/ployd-sync, and ployd-build-agent, the
# in-pod driver (fetch tarball, detect, install, build, ployd-sync).
# For server apps (WP-13) it also carries railpack (build plans, no
# Dockerfile) and buildctl, the client of the build pod's rootless BuildKit
# sidecar (moby/buildkit:<BUILDKIT_VERSION>-rootless, run by ployd-build).
# RAILPACK_VERSION must match internal/build/image.RailpackVersion (the
# frontend image is the same version).
#
#   docker build -f build/builder.Dockerfile -t ployd.local/ployd-builder:e2e .
#
# One image per Node.js major line; ployd-build maps "24" to this one
# (PLOYD_BUILDER_IMAGES). Runs as the node user (uid 1000) with a
# read-only root filesystem: everything a build writes goes to /workspace,
# /tmp or the project's /cache volume.

ARG NODE_IMAGE=node:24-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202
ARG BUILDKIT_VERSION=v0.35.1

FROM moby/buildkit:${BUILDKIT_VERSION} AS buildkit

FROM rust:1-bookworm AS sync
WORKDIR /src
COPY Cargo.toml Cargo.lock rust-toolchain.toml ./
COPY crates ./crates
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/src/target \
    cargo build --release --locked -p ployd-sync && \
    install -D target/release/ployd-sync /out/ployd-sync

FROM golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS agent
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X github.com/thebluefowl/ployd/internal/version.Version=${VERSION} -X github.com/thebluefowl/ployd/internal/version.Commit=${COMMIT}" \
      -o /out/ployd-build-agent ./cmd/ployd-build-agent
ARG RAILPACK_VERSION=v0.46.0
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOBIN=/out go install -trimpath \
      -ldflags "-s -w -X github.com/railwayapp/railpack/cli.Version=${RAILPACK_VERSION}" \
      github.com/railwayapp/railpack/cmd/cli@${RAILPACK_VERSION} && \
    mv /out/cli /out/railpack

FROM ${NODE_IMAGE}
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates && \
    rm -rf /var/lib/apt/lists/* && \
    corepack enable
COPY --from=sync /out/ployd-sync /usr/local/bin/ployd-sync
COPY --from=agent /out/ployd-build-agent /usr/local/bin/ployd-build-agent
COPY --from=agent /out/railpack /usr/local/bin/railpack
COPY --from=buildkit /usr/bin/buildctl /usr/local/bin/buildctl
ENV PLOYD_SYNC_BIN=/usr/local/bin/ployd-sync \
    COREPACK_ENABLE_DOWNLOAD_PROMPT=0
USER 1000:1000
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/ployd-build-agent"]
