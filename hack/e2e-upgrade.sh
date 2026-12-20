#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# WP-33 upgrade e2e: installs the previous release on the kind cluster
# (make kind-up first), deploys a fixture, upgrades to this checkout under
# a load loop on the edge and fails on any failed request.
#
#   hack/e2e-upgrade.sh [PREV_REF]
#
# PREV_REF is a git ref: the latest v* tag when there is one, else
# origin/main (so a PR upgrades from main's chart and images).
set -euo pipefail
cd "$(dirname "$0")/.."

repo=${PLOYD_IMAGE_REPO:-ployd.local}
cluster=${KIND_CLUSTER:-ployd}
ref=${1:-$(git describe --tags --abbrev=0 --match 'v*' origin/main 2>/dev/null || echo origin/main)}
work=$(mktemp -d)
trap 'git worktree remove --force "$work/prev" 2>/dev/null || true; rm -rf "$work"' EXIT

echo "previous release: $ref"
git worktree add --detach "$work/prev" "$ref" >/dev/null
make -C "$work/prev" images IMAGE_TAG=prev IMAGE_REPO="$repo" VERSION="prev-$ref"
make -C "$work/prev" kind-load IMAGE_TAG=prev IMAGE_REPO="$repo" KIND_CLUSTER="$cluster"
make kind-load IMAGE_TAG=e2e IMAGE_REPO="$repo"

PLOYD_E2E_UPGRADE_FROM="$work/prev/charts/ployd" PLOYD_E2E_UPGRADE_FROM_TAG=prev \
  PLOYD_IMAGE_REPO="$repo" PLOYD_IMAGE_TAG=e2e \
  go test -tags e2e -count=1 -timeout 45m -v -run TestUpgradeFromPrevious ./test/e2e/...
