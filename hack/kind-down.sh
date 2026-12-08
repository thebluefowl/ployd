#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
set -euo pipefail
kind delete cluster --name "${KIND_CLUSTER:-ployd}"
