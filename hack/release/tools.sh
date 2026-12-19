#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Installs the release tools at pinned versions into $RELEASE_BIN
# (default bin/release) and prints that directory. `go install pkg@version`
# checks every module against the Go checksum database, so a version here
# also pins the bytes. The release workflow, its PR rehearsal (ci.yml job
# release-pipeline) and a local run all use these:
#
#   export PATH="$(hack/release/tools.sh):$PATH"
set -euo pipefail
cd "$(dirname "$0")/../.."

COSIGN_VERSION=v3.1.7
SYFT_VERSION=v1.58.0
HELM_VERSION=v3.22.2
CRANE_VERSION=v0.22.1

bin="${RELEASE_BIN:-$PWD/bin/release}"
mkdir -p "$bin"

install() { # <binary> <package> <version>
  local stamp="$bin/.$1-$3"
  if [[ -x $bin/$1 && -f $stamp ]]; then return; fi
  echo "installing $1 $3" >&2
  # A tool may need a newer Go than the repo (cosign v3.1.7 needs 1.27), and
  # CI pins GOTOOLCHAIN=local; let go fetch the toolchain the module names,
  # which is itself checked against the checksum database.
  GOTOOLCHAIN=auto GOBIN="$bin" GOFLAGS=-mod=mod go install "$2@$3" >&2
  rm -f "$bin/.$1-"*
  touch "$stamp"
}

install cosign github.com/sigstore/cosign/v3/cmd/cosign "$COSIGN_VERSION"
install syft github.com/anchore/syft/cmd/syft "$SYFT_VERSION"
install helm helm.sh/helm/v3/cmd/helm "$HELM_VERSION"
install crane github.com/google/go-containerregistry/cmd/crane "$CRANE_VERSION"

echo "$bin"
