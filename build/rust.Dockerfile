# syntax=docker/dockerfile:1
# SPDX-License-Identifier: AGPL-3.0-only
#
# Builds one Rust binary (crate = binary name) into a distroless image:
#   docker build -f build/rust.Dockerfile --build-arg CRATE=ployd-edge -t ployd-edge-rs .

FROM rust:1-bookworm AS build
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

FROM gcr.io/distroless/cc-debian12:nonroot
COPY --from=build /out/app /app
USER 65532:65532
ENTRYPOINT ["/app"]
