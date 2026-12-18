# syntax=docker/dockerfile:1
# SPDX-License-Identifier: AGPL-3.0-only
#
# Builds one Go command from cmd/<CMD> into a distroless image:
#   docker build -f build/go.Dockerfile --build-arg CMD=ployd-api -t ployd-api .

# Base images are pinned by digest so a release rebuilds bit for bit (WP-34).
FROM golang:1.26@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f AS build
ARG CMD
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
# Packages the commands import besides internal/: CRD types, contracts,
# migrations, and the fixtures cmd/fake-github embeds.
COPY api ./api
COPY contracts ./contracts
COPY migrations ./migrations
COPY test/fixtures ./test/fixtures
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    test -n "$CMD" && \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X github.com/thebluefowl/ployd/internal/version.Version=${VERSION} -X github.com/thebluefowl/ployd/internal/version.Commit=${COMMIT}" \
      -o /out/app ./cmd/${CMD}

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/app /app
USER 65532:65532
ENTRYPOINT ["/app"]
