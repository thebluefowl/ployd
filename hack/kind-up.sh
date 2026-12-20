#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Creates the local kind cluster with Ployd's dependencies: Envoy Gateway
# (Gateway API), cert-manager with a self-signed development CA, and
# SeaweedFS as the S3 object store. Safe to run again: an existing cluster
# is reused and every install is an upgrade.
#
# WP-32 options:
#   KIND_CNPG=1         also install CloudNativePG and its barman-cloud
#                       plugin (postgres.mode cnpg, backups).
#   KIND_S3_HOST=name   run SeaweedFS as a Docker container outside the
#                       cluster (hack/kind/s3-host.sh) instead of in it, so
#                       its data survives deleting the cluster (restore drill).
set -euo pipefail

CLUSTER=${KIND_CLUSTER:-ployd}
ENVOY_GATEWAY_VERSION=${ENVOY_GATEWAY_VERSION:-v1.10.0}
CERT_MANAGER_VERSION=${CERT_MANAGER_VERSION:-v1.21.3}
SEAWEEDFS_VERSION=${SEAWEEDFS_VERSION:-4.57}
KIND_NODE_IMAGE=${KIND_NODE_IMAGE:-}
# The bundled image registry (WP-13) as pods name it, and its ClusterIP.
REGISTRY_HOST=${REGISTRY_HOST:-ployd-registry.ployd-system:5000}
REGISTRY_IP=${REGISTRY_IP:-10.96.100.100}
KIND_CNPG=${KIND_CNPG:-0}
CNPG_VERSION=${CNPG_VERSION:-1.27.0}
CNPG_BARMAN_PLUGIN_VERSION=${CNPG_BARMAN_PLUGIN_VERSION:-0.6.0}
KIND_S3_HOST=${KIND_S3_HOST:-}
# lite or full: also install the bundled Loki and Prometheus (WP-20, the
# alerts e2e); install the chart with --set observability.level=<same>.
PLOYD_OBSERVABILITY=${PLOYD_OBSERVABILITY:-off}

here=$(cd "$(dirname "$0")" && pwd)
for tool in kind kubectl helm docker; do
  command -v "$tool" >/dev/null || { echo "kind-up: $tool is not installed" >&2; exit 1; }
done

step() { printf '\n==> %s\n' "$*"; }
# retry N cmd...: run cmd until it succeeds, at most N times, 3s apart
# (webhooks can take a few seconds to answer after their pods are ready).
retry() {
  local n=$1; shift
  for ((i = 1; i <= n; i++)); do
    "$@" && return 0
    sleep 3
  done
  return 1
}
start=$(date +%s)

if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  step "Reusing kind cluster $CLUSTER"
else
  step "Creating kind cluster $CLUSTER"
  args=(--name "$CLUSTER" --config "$here/kind/cluster.yaml" --wait 120s)
  [[ -n $KIND_NODE_IMAGE ]] && args+=(--image "$KIND_NODE_IMAGE")
  kind create cluster "${args[@]}"
fi
kubectl config use-context "kind-$CLUSTER" >/dev/null

# WP-13: node containerd pulls the bundled registry's images from its
# fixed ClusterIP (hack/kind/registry-mirror.sh).
step "Pointing node containerd at the bundled image registry ($REGISTRY_HOST -> $REGISTRY_IP)"
REGISTRY_HOST=$REGISTRY_HOST REGISTRY_IP=$REGISTRY_IP "$here/kind/registry-mirror.sh" "$CLUSTER"

# The three installs are independent, so run them side by side.
step "Installing Envoy Gateway $ENVOY_GATEWAY_VERSION, cert-manager $CERT_MANAGER_VERSION and SeaweedFS $SEAWEEDFS_VERSION"
logs=$(mktemp -d)
helm upgrade --install eg oci://docker.io/envoyproxy/gateway-helm \
  --version "$ENVOY_GATEWAY_VERSION" -n envoy-gateway-system --create-namespace \
  --wait --timeout 5m >"$logs/eg" 2>&1 &
eg=$!
helm upgrade --install cert-manager oci://quay.io/jetstack/charts/cert-manager \
  --version "$CERT_MANAGER_VERSION" -n cert-manager --create-namespace \
  --set crds.enabled=true --wait --timeout 5m >"$logs/cm" 2>&1 &
cm=$!
if [[ -n $KIND_S3_HOST ]]; then
  s3ip=$(SEAWEEDFS_VERSION=$SEAWEEDFS_VERSION "$here/kind/s3-host.sh" "$KIND_S3_HOST")
  echo "SeaweedFS runs outside the cluster: container $KIND_S3_HOST at $s3ip"
  sed "s/HOST_IP/$s3ip/" "$here/kind/seaweedfs-host.yaml" | kubectl apply -f - >"$logs/sw" 2>&1
else
  sed "s/SEAWEEDFS_VERSION/$SEAWEEDFS_VERSION/" "$here/kind/seaweedfs.yaml" | kubectl apply -f - >"$logs/sw" 2>&1
fi
fail=0
wait $eg || { echo "Envoy Gateway install failed:"; cat "$logs/eg"; fail=1; }
wait $cm || { echo "cert-manager install failed:"; cat "$logs/cm"; fail=1; }
[[ $fail == 0 ]] || exit 1

step "Configuring the GatewayClass and the development CA"
retry 20 kubectl apply -f "$here/kind/gatewayclass.yaml"
retry 20 kubectl apply -f "$here/kind/issuers.yaml"

if [[ $KIND_CNPG == 1 ]]; then
  # The operator first; the plugin (a CNPG-I sidecar injector with
  # cert-manager certificates) needs its CRDs and cert-manager.
  step "Installing CloudNativePG $CNPG_VERSION and plugin-barman-cloud $CNPG_BARMAN_PLUGIN_VERSION"
  retry 5 kubectl apply --server-side --force-conflicts -f \
    "https://raw.githubusercontent.com/cloudnative-pg/cloudnative-pg/release-${CNPG_VERSION%.*}/releases/cnpg-${CNPG_VERSION}.yaml"
  kubectl -n cnpg-system rollout status deploy/cnpg-controller-manager --timeout=180s
  retry 20 kubectl apply -f \
    "https://github.com/cloudnative-pg/plugin-barman-cloud/releases/download/v${CNPG_BARMAN_PLUGIN_VERSION}/manifest.yaml"
fi

step "Waiting for everything to be ready"
kubectl wait --for=condition=Accepted gatewayclass/ployd --timeout=120s
kubectl wait --for=condition=Ready clusterissuer/ployd-selfsigned clusterissuer/ployd-dev-ca --timeout=120s
if [[ -z $KIND_S3_HOST ]]; then
  kubectl -n seaweedfs rollout status deploy/seaweedfs --timeout=180s
fi
if [[ $KIND_CNPG == 1 ]]; then
  kubectl -n cnpg-system wait --for=condition=Available deploy --all --timeout=180s
fi

if [[ $PLOYD_OBSERVABILITY == lite || $PLOYD_OBSERVABILITY == full ]]; then
  step "Installing Loki and Prometheus ($PLOYD_OBSERVABILITY)"
  "$here/install-prereqs.sh" --profile small --observability "$PLOYD_OBSERVABILITY" \
    --skip envoy-gateway,cert-manager,cnpg,barman-cloud,seaweedfs
fi

printf '\nkind cluster %s is ready in %ss.\n' "$CLUSTER" "$(( $(date +%s) - start ))"
