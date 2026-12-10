#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Runs a command up to three times, 20 s apart: image builds pull base
# images from Docker Hub, which now and then answers 502 or 429 for a
# moment (wave 6: a builder image build failed on one 502 in CI).
#
#   hack/retry.sh <command> [args...]
set -uo pipefail
for attempt in 1 2 3; do
  "$@" && exit 0
  status=$?
  if [[ $attempt == 3 ]]; then
    exit "$status"
  fi
  echo "retry.sh: '$1' failed with $status (attempt $attempt of 3); retrying in 20 s" >&2
  sleep 20
done
