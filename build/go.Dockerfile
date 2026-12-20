# syntax=docker/dockerfile:1
# SPDX-License-Identifier: AGPL-3.0-only
#
# Builds one Go command from cmd/<CMD> into a distroless image:
#   docker build -f build/go.Dockerfile --build-arg CMD=ployd-api -t ployd-api .

FROM golang:1.26@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS build
ARG CMD
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
# Packages the commands import besides internal/: CRD types and YAML, contracts,
# migrations, and the fixtures cmd/fake-github embeds.
COPY api ./api
COPY contracts ./contracts
COPY charts/ployd/embed.go ./charts/ployd/embed.go
COPY charts/ployd/crds ./charts/ployd/crds
COPY migrations ./migrations
COPY test/fixtures ./test/fixtures
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    test -n "$CMD" && \
    CGO_ENABLED=0 go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X github.com/thebluefowl/ployd/internal/version.Version=${VERSION} -X github.com/thebluefowl/ployd/internal/version.Commit=${COMMIT}" \
      -o /out/app ./cmd/${CMD}

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/app /app
USER 65532:65532
ENTRYPOINT ["/app"]
