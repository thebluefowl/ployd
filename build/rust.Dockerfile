# syntax=docker/dockerfile:1
# SPDX-License-Identifier: AGPL-3.0-only
#
# Builds one Rust binary (crate = binary name) into a distroless image:
#   docker build -f build/rust.Dockerfile --build-arg CRATE=ployd-edge -t ployd-edge .

# Base images are pinned by digest so a release rebuilds bit for bit (WP-34).
FROM rust:1-bookworm@sha256:348bbd81d9ca743b08e1093f830fb4c0460cedbf34e99689bb8f68872a33efd8 AS build
ARG CRATE
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY crates ./crates
# ployd-proto's build.rs compiles contracts/edge.proto.
COPY contracts ./contracts
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/src/target \
    test -n "$CRATE" && \
    cargo build --release --locked -p "$CRATE" && \
    mkdir -p /out && cp "target/release/$CRATE" /out/app

FROM gcr.io/distroless/cc-debian12:nonroot@sha256:9dac0a79194e45a7da0158a9c6da57b217585af0786db3845d1f0ec1a0dd182f
COPY --from=build /out/app /app
USER 65532:65532
ENTRYPOINT ["/app"]
