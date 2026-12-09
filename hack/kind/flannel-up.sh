#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Creates the kind cluster "ployd-flannel" (hack/kind/cluster-flannel.yaml):
# no kindnet, flannel instead, so NetworkPolicy objects are accepted but
# never enforced. Only the installer preflight's negative e2e uses it.
set -euo pipefail

CLUSTER=${KIND_CLUSTER:-ployd-flannel}
FLANNEL_VERSION=${FLANNEL_VERSION:-v0.26.7}
CNI_PLUGINS_VERSION=${CNI_PLUGINS_VERSION:-v1.6.2}
here=$(cd "$(dirname "$0")" && pwd)

for tool in kind kubectl docker curl; do
  command -v "$tool" >/dev/null || { echo "flannel-up: $tool is not installed" >&2; exit 1; }
done

if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  # No --wait: nodes stay NotReady until a CNI is installed.
  kind create cluster --name "$CLUSTER" --config "$here/cluster-flannel.yaml"
fi
kubectl config use-context "kind-$CLUSTER" >/dev/null

# flannel delegates to the reference "bridge" plugin, which kind's node
# image does not ship (kindnet uses ptp): copy the plugins into each node.
arch=$(uname -m); case $arch in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac
tmp=$(mktemp -d)
curl -fsSL "https://github.com/containernetworking/plugins/releases/download/${CNI_PLUGINS_VERSION}/cni-plugins-linux-${arch}-${CNI_PLUGINS_VERSION}.tgz" \
  | tar -xz -C "$tmp" ./bridge ./host-local ./portmap ./loopback
for node in $(kind get nodes --name "$CLUSTER"); do
  for p in bridge host-local portmap loopback; do
    docker cp "$tmp/$p" "$node:/opt/cni/bin/$p"
  done
done
rm -rf "$tmp"

kubectl apply -f "https://github.com/flannel-io/flannel/releases/download/${FLANNEL_VERSION}/kube-flannel.yml"
kubectl -n kube-flannel rollout status daemonset/kube-flannel-ds --timeout=180s
kubectl wait --for=condition=Ready nodes --all --timeout=180s
kubectl -n kube-system rollout status deployment/coredns --timeout=180s
echo "kind cluster $CLUSTER is up with flannel (NetworkPolicy is not enforced)."
