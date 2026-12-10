#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# WP-13: every node of kind cluster $1 pulls the bundled registry's images
# (ployd-registry.ployd-system:5000/<team>/<project>@sha256:...) over plain
# HTTP from the registry Service's fixed ClusterIP (registry.dev.clusterIP
# in charts/ployd/values-kind.yaml and hack/kind/values-small-kind.yaml),
# since node containerd does not use cluster DNS. Needs the
# containerdConfigPatches entry of hack/kind/cluster.yaml (config_path).
# Idempotent; used by hack/kind-up.sh and make kind-up-small.
set -euo pipefail
CLUSTER=${1:-${KIND_CLUSTER:-ployd}}
REGISTRY_HOST=${REGISTRY_HOST:-ployd-registry.ployd-system:5000}
REGISTRY_IP=${REGISTRY_IP:-10.96.100.100}
for node in $(kind get nodes --name "$CLUSTER"); do
  dir="/etc/containerd/certs.d/$REGISTRY_HOST"
  docker exec "$node" mkdir -p "$dir"
  printf 'server = "http://%s"\n\n[host."http://%s:5000"]\n  capabilities = ["pull", "resolve"]\n' \
    "$REGISTRY_HOST" "$REGISTRY_IP" | docker exec -i "$node" cp /dev/stdin "$dir/hosts.toml"
done
