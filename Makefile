# SPDX-License-Identifier: AGPL-3.0-only
#
# make help lists the targets.

SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help

GO        ?= go
CARGO     ?= cargo
PNPM      ?= pnpm
HELM      ?= helm
KIND      ?= kind
KIND_CLUSTER ?= ployd
IMAGE_REPO ?= ployd.local
IMAGE_TAG  ?= e2e
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT    ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
# Go commands that ship as images. Later packages add theirs.
GO_IMAGES ?= ployd-api ployd-operator ployd-build fake-github ployd-preflight ployd-edge
# The build pod image (Node.js + ployd-sync + ployd-build-agent).
BUILDER_IMAGE ?= ployd-builder

export KIND_CLUSTER

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z0-9_-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  %-14s %s\n", $$1, $$2}'

.PHONY: deps
deps: ## Install JS dependencies
	$(PNPM) install --frozen-lockfile

.PHONY: build
build: ## Build Go, Rust and TS
	$(GO) build ./...
	$(CARGO) build --workspace
	$(PNPM) -r run build

.PHONY: cli
cli: ## Build the ployd CLI into bin/ployd
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X github.com/thebluefowl/ployd/internal/version.Version=$(VERSION) -X github.com/thebluefowl/ployd/internal/version.Commit=$(COMMIT)" -o bin/ployd ./cmd/ployd

.PHONY: test
test: test-go test-rust test-ts ## Run all unit tests

.PHONY: test-go
test-go:
	$(GO) test -race ./...

.PHONY: test-db
test-db: ## Run the Postgres tests (needs PLOYD_TEST_DATABASE_URL, e.g. postgres://postgres@localhost:5432/postgres)
	@test -n "$(PLOYD_TEST_DATABASE_URL)" || { echo "PLOYD_TEST_DATABASE_URL is not set" >&2; exit 1; }
	$(GO) test -race -count=1 ./internal/db/... ./migrations/... ./internal/apiserver/... ./internal/jobs/...

.PHONY: test-stream
test-stream: ## Run the SSE and edge control stream tests (needs PLOYD_TEST_DATABASE_URL; PLOYD_TEST_S3_ENDPOINT optional)
	@test -n "$(PLOYD_TEST_DATABASE_URL)" || { echo "PLOYD_TEST_DATABASE_URL is not set" >&2; exit 1; }
	$(GO) test -race -count=1 ./internal/apiserver/sse/... ./internal/edgeserver/...

.PHONY: test-build
test-build: ## Run the builder tests on Postgres (+ SeaweedFS and ployd-sync when PLOYD_TEST_S3_ENDPOINT/PLOYD_TEST_SYNC_BIN are set)
	@test -n "$(PLOYD_TEST_DATABASE_URL)" || { echo "PLOYD_TEST_DATABASE_URL is not set" >&2; exit 1; }
	$(GO) test -race -count=1 ./internal/build/...

.PHONY: test-rust
test-rust:
	$(CARGO) test --workspace

.PHONY: test-ts
test-ts:
	$(PNPM) -r run test

.PHONY: lint
lint: lint-go lint-rust lint-ts lint-chart headers ## Run every linter

.PHONY: lint-go
lint-go:
	golangci-lint run ./...

.PHONY: lint-rust
lint-rust:
	$(CARGO) fmt --all --check
	$(CARGO) clippy --workspace --all-targets -- -D warnings

.PHONY: lint-ts
lint-ts:
	$(PNPM) run lint
	$(PNPM) -r run typecheck

.PHONY: lint-chart
lint-chart:
	$(HELM) lint charts/ployd

# Kubernetes version of the envtest API server (etcd + kube-apiserver).
ENVTEST_K8S_VERSION ?= 1.34.1
ENVTEST_BIN_DIR ?= $(CURDIR)/bin/envtest

.PHONY: test-envtest
test-envtest: ## Check the CRDs' validation against a real API server (envtest)
	assets="$$($(GO) tool -modfile=tools/go.mod setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(ENVTEST_BIN_DIR) -p path)"; \
	  test -n "$$assets"; \
	  KUBEBUILDER_ASSETS="$$assets" $(GO) test -tags envtest -count=1 -v ./api/...

.PHONY: test-contracts
test-contracts: ## Validate every contract example
	$(GO) test ./contracts/...

.PHONY: headers
headers: ## Check SPDX license headers
	hack/check-headers.sh

.PHONY: test-operator
test-operator: ## Run ployd-operator's envtest suite against Postgres (needs PLOYD_TEST_DATABASE_URL)
	@test -n "$(PLOYD_TEST_DATABASE_URL)" || { echo "PLOYD_TEST_DATABASE_URL is not set" >&2; exit 1; }
	assets="$$($(GO) tool -modfile=tools/go.mod setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(ENVTEST_BIN_DIR) -p path)"; \
	  test -n "$$assets"; \
	  KUBEBUILDER_ASSETS="$$assets" $(GO) test -tags envtest -count=1 -v ./internal/operator/...

.PHONY: generate
generate: ## Regenerate code from contracts/ and api/ (Go, TS; Rust builds its own)
	$(GO) generate ./...
	$(PNPM) --filter @ployd/api-client run generate

.PHONY: images
images: images-go image-builder ## Build every image as $(IMAGE_REPO)/<name>:$(IMAGE_TAG)

.PHONY: images-go
images-go: ## Build the Go images (build/go.Dockerfile)
	@for cmd in $(GO_IMAGES); do \
	  hack/retry.sh docker build -f build/go.Dockerfile --build-arg CMD=$$cmd \
	    --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
	    -t $(IMAGE_REPO)/$$cmd:$(IMAGE_TAG) . || exit 1; \
	done

.PHONY: image-builder
image-builder: ## Build the builder pod image as $(IMAGE_REPO)/$(BUILDER_IMAGE):$(IMAGE_TAG)
	hack/retry.sh docker build -f build/builder.Dockerfile \
	  --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
	  -t $(IMAGE_REPO)/$(BUILDER_IMAGE):$(IMAGE_TAG) .

.PHONY: changelog
changelog: ## Print release notes since the previous tag
	$(GO) run ./hack/changelog

.PHONY: kind-up
kind-up: ## Create the kind cluster with Envoy Gateway, cert-manager and SeaweedFS
	hack/kind-up.sh

.PHONY: kind-down
kind-down: ## Delete the kind cluster
	hack/kind-down.sh

.PHONY: kind-load
kind-load: images kind-load-only ## Build the images and load them into kind

.PHONY: kind-load-only
kind-load-only: ## Load images already built (or docker-loaded) into kind
	@for cmd in $(GO_IMAGES) $(BUILDER_IMAGE); do \
	  $(KIND) load docker-image --name $(KIND_CLUSTER) $(IMAGE_REPO)/$$cmd:$(IMAGE_TAG) ; \
	done

.PHONY: install-prereqs
install-prereqs: ## Install Ployd's dependencies for PROFILE (small|standard) on the current cluster
	hack/install-prereqs.sh --profile $(or $(PROFILE),small)

.PHONY: kind-up-small
kind-up-small: ## Create a 3-node kind cluster with the small profile's prerequisites
	@if ! $(KIND) get clusters 2>/dev/null | grep -qx "$(KIND_CLUSTER)"; then \
	  $(KIND) create cluster --name $(KIND_CLUSTER) --config hack/kind/cluster-3node.yaml --wait 120s; \
	fi
	kubectl config use-context kind-$(KIND_CLUSTER)
	hack/kind/registry-mirror.sh $(KIND_CLUSTER)
	hack/install-prereqs.sh --profile small --dev-ca

.PHONY: e2e-install-small
e2e-install-small: kind-load ## helm install the small profile on the kind-up-small cluster: Ready < 5 min, idle footprint
	PLOYD_E2E_PROFILE=small PLOYD_IMAGE_REPO=$(IMAGE_REPO) PLOYD_IMAGE_TAG=$(IMAGE_TAG) \
	  $(GO) test -tags e2e -count=1 -timeout 20m -v -run TestInstallSmallProfile ./test/e2e/...

.PHONY: e2e-upgrade
e2e-upgrade: ## WP-33: upgrade from the previous release (latest v* tag, else origin/main) under load (make kind-up first)
	hack/e2e-upgrade.sh $(PREV_REF)

.PHONY: footprint-baseline
footprint-baseline: ## Rewrite charts/ployd/footprint/small.json from the small profile (needs helm)
	UPDATE_FOOTPRINT=1 PLOYD_REQUIRE_HELM=1 $(GO) test -count=1 -run TestSmallProfileFootprint ./test/footprint/...

.PHONY: e2e-restore
e2e-restore: ## WP-32 restore drill (deletes and recreates the cluster; run KIND_CNPG=1 KIND_S3_HOST=ployd-s3 make kind-up kind-load first)
	PLOYD_E2E_RESTORE=1 KIND_CNPG=1 KIND_S3_HOST=$${KIND_S3_HOST:-ployd-s3} \
	  PLOYD_IMAGE_REPO=$(IMAGE_REPO) PLOYD_IMAGE_TAG=$(IMAGE_TAG) \
	  $(GO) test -tags e2e -count=1 -timeout 80m -run TestRestoreDrill -v ./test/e2e/...

.PHONY: fixtures-build
fixtures-build: ## Install and build every benchmark fixture (npm ci && npm run build)
	hack/build-fixtures.sh

.PHONY: bench
bench: ## Run the build-speed benchmark against the installed chart (results in test/bench/out)
	$(GO) test -tags bench -count=1 -timeout 230m -v ./test/bench/

.PHONY: bench-edge
bench-edge: ## Go edge latency benchmark (p99 < 5 ms at 5,000 req/s, server on 1 core); knobs BENCH_RPS/SECS/CONNS
	CGO_ENABLED=0 $(GO) run ./cmd/ployd-edge-bench

.PHONY: e2e-phase1
e2e-phase1: kind-load ## The Phase 1 gate (docs/PHASE1.md): next-app-shape end to end on the kind cluster (make kind-up first)
	PLOYD_E2E_PHASE1=1 PLOYD_IMAGE_REPO=$(IMAGE_REPO) PLOYD_IMAGE_TAG=$(IMAGE_TAG) \
	  $(GO) test -tags e2e -count=1 -timeout 45m -v -run 'TestPhase1Gate' ./test/e2e/...

.PHONY: e2e
e2e: kind-load ## Run the e2e suite against the kind cluster (run make kind-up first)
	PLOYD_IMAGE_REPO=$(IMAGE_REPO) PLOYD_IMAGE_TAG=$(IMAGE_TAG) \
	  $(GO) test -tags e2e -count=1 -timeout 25m -v ./test/e2e/...

.PHONY: e2e-next
e2e-next: kind-load ## WP-15 Next.js and NestJS e2e on the kind cluster (run make kind-up first)
	PLOYD_E2E_NEXT=1 PLOYD_IMAGE_REPO=$(IMAGE_REPO) PLOYD_IMAGE_TAG=$(IMAGE_TAG) \
	  $(GO) test -tags e2e -count=1 -timeout 38m -v -run 'TestNextISR|TestNestJSRollingUpdate|TestNextAppShape' ./test/e2e/...

.PHONY: e2e-drain-jobs
e2e-drain-jobs: kind-load ## WP-16 waitUntil drain and WP-19a HTTP jobs e2e on the kind cluster (run make kind-up first)
	PLOYD_E2E_DRAIN=1 PLOYD_E2E_JOBS=1 PLOYD_IMAGE_REPO=$(IMAGE_REPO) PLOYD_IMAGE_TAG=$(IMAGE_TAG) \
	  $(GO) test -tags e2e -count=1 -timeout 38m -v -run 'TestWaitUntilSurvivesADeploy|TestHTTPJobs' ./test/e2e/...
