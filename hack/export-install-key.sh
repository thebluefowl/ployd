#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Exports Ployd's install key (Secret ployd-install-key) as a Secret
# manifest, to store OUTSIDE the cluster (a password manager or a vault).
# Every secret env var in Postgres is sealed with it; a Postgres backup is
# worthless without it. Run it once after `helm install`, and again after
# every key rotation.
#
#   hack/export-install-key.sh [-n namespace] [-r release] > ployd-install-key.yaml
#
# Restoring (docs/RESTORE.md): before `helm install` into the new cluster,
#
#   kubectl create namespace ployd-system
#   kubectl create -f ployd-install-key.yaml   # create, not apply: apply would
#                                              # copy the key into an annotation
#
# The manifest carries Helm's ownership metadata, so the install adopts the
# Secret and keeps its keys (the chart only generates a key when none
# exists). Needs kubectl (or $KUBECTL) with read access to the Secret.
set -euo pipefail

ns=ployd-system
rel=ployd
while getopts "n:r:h" o; do
  case $o in
    n) ns=$OPTARG ;;
    r) rel=$OPTARG ;;
    *) sed -n '3,20p' "$0" >&2; exit 2 ;;
  esac
done
kubectl=${KUBECTL:-kubectl}

# One "key: value" line per data entry (values stay base64, as stored).
data=$("$kubectl" -n "$ns" get secret ployd-install-key \
  -o go-template='{{range $k, $v := .data}}{{printf "  %s: %s\n" $k $v}}{{end}}')
if [[ -z $data ]]; then
  echo "export-install-key: Secret $ns/ployd-install-key has no data" >&2
  exit 1
fi
if ! grep -q '^  current: ' <<<"$data"; then
  echo "export-install-key: Secret $ns/ployd-install-key has no \"current\" entry; is it Ployd's install key?" >&2
  exit 1
fi

current=$(sed -n 's/^  current: //p' <<<"$data" | base64 -d)

cat <<YAML
# Ployd install key exported $(date -u +%Y-%m-%dT%H:%M:%SZ) from namespace $ns.
# SECRET: whoever holds this file can decrypt every env var in a backup.
# Keep it outside the cluster. Restore: docs/RESTORE.md, with
#   helm install ... --set secrets.installKeyId=$current
apiVersion: v1
kind: Secret
metadata:
  name: ployd-install-key
  namespace: $ns
  labels:
    app.kubernetes.io/managed-by: Helm
    app.kubernetes.io/part-of: ployd
  annotations:
    meta.helm.sh/release-name: $rel
    meta.helm.sh/release-namespace: $ns
    helm.sh/resource-policy: keep
type: Opaque
data:
$data
YAML
