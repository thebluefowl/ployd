#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Installs the dependencies the Ployd chart expects, sized for an install
# profile (charts/ployd/README.md, "Prerequisites"):
#
#   Envoy Gateway   + the GatewayClass "ployd" and its EnvoyProxy sizing
#   cert-manager    (TLS; the chart adds the ACME issuer, gateway.acme)
#   CloudNativePG   the operator (postgres.mode cnpg)
#   barman-cloud    CloudNativePG's backup plugin (backup.enabled, on in
#                   both profiles); after cert-manager and CloudNativePG,
#                   which it needs (its TLS certificates, CNPG-I)
#   SeaweedFS       the bundled object store (one process, one volume),
#                   its S3 credentials in Secret ployd-seaweedfs-s3 in the
#                   Ployd namespace and the bucket
#   Loki, Prometheus  observability lite/full, in ployd-observability
#
# Sizes and what to install come from hack/prereqs/<profile>.env; turn a
# part off when the cluster already runs it (or you use a cloud service):
#
#   hack/install-prereqs.sh --profile small [--skip cert-manager,barman-cloud]
#       [--observability off|lite|full|external] [--dev-ca] [--namespace ployd-system]
#
# --dev-ca adds the development CA issuer "ployd-dev-ca" (kind, e2e).
# Safe to run again: every step is an apply or an upgrade, and generated
# credentials are kept.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
ENVOY_GATEWAY_VERSION=${ENVOY_GATEWAY_VERSION:-v1.10.0}
CERT_MANAGER_VERSION=${CERT_MANAGER_VERSION:-v1.21.3}
CNPG_VERSION=${CNPG_VERSION:-1.27.0}
CNPG_BARMAN_PLUGIN_VERSION=${CNPG_BARMAN_PLUGIN_VERSION:-0.6.0}
SEAWEEDFS_VERSION=${SEAWEEDFS_VERSION:-4.57}
LOKI_VERSION=${LOKI_VERSION:-3.5.0}
PROMETHEUS_VERSION=${PROMETHEUS_VERSION:-v3.5.0}

profile=small
skip=,
observability=
dev_ca=0
namespace=ployd-system
bucket=${PLOYD_BUCKET:-ployd}

usage() { sed -n '3,26p' "$0" | sed 's/^# \{0,1\}//'; }
while [[ $# -gt 0 ]]; do
  case $1 in
    --profile) profile=$2; shift 2 ;;
    --skip) skip=",$2,"; shift 2 ;;
    --observability) observability=$2; shift 2 ;;
    --dev-ca) dev_ca=1; shift ;;
    --namespace) namespace=$2; shift 2 ;;
    -h | --help) usage; exit 0 ;;
    *) echo "install-prereqs: unknown argument $1" >&2; usage >&2; exit 2 ;;
  esac
done

envfile=$here/prereqs/$profile.env
[[ -f $envfile ]] || { echo "install-prereqs: no profile $profile ($envfile)" >&2; exit 2; }
# shellcheck disable=SC1090
set -a; source "$envfile"; set +a
[[ -n $observability ]] && OBSERVABILITY=$observability
case $OBSERVABILITY in
  off | external) ;;
  lite) LOKI_RETENTION=168h; PROMETHEUS_RETENTION=7d ;;
  full) LOKI_RETENTION=336h; PROMETHEUS_RETENTION=30d ;;
  *) echo "install-prereqs: --observability must be off, lite, full or external" >&2; exit 2 ;;
esac
# Platform admins can set the logs retention (the PloydConfig
# spec.retention.logsDays caps what the API shows); default: the level's.
[[ -n ${LOGS_RETENTION_DAYS:-} ]] && LOKI_RETENTION=$(( LOGS_RETENTION_DAYS * 24 ))h
PLOYD_NAMESPACE=$namespace
export PLOYD_NAMESPACE LOKI_RETENTION PROMETHEUS_RETENTION SEAWEEDFS_VERSION LOKI_VERSION PROMETHEUS_VERSION

for tool in kubectl helm; do
  command -v "$tool" >/dev/null || { echo "install-prereqs: $tool is not installed" >&2; exit 1; }
done

wanted() { # wanted <name> <INSTALL_ flag value>
  [[ $skip != *",$1,"* && ${2:-1} != 0 ]]
}
step() { printf '\n==> %s\n' "$*"; }
retry() {
  local n=$1; shift
  for ((i = 1; i <= n; i++)); do
    "$@" && return 0
    sleep 3
  done
  return 1
}
# render <file>: the manifest with every __NAME__ replaced by $NAME.
render() {
  local text name
  text=$(<"$1")
  while read -r name; do
    [[ -n $name ]] || continue
    local var=${name#__}; var=${var%__}
    [[ -n ${!var:-} ]] || { echo "install-prereqs: $1 needs $var" >&2; return 1; }
    text=${text//$name/${!var}}
  done < <(grep -o '__[A-Z0-9_]*__' "$1" | sort -u)
  printf '%s\n' "$text"
}
start=$(date +%s)
echo "Profile $profile ($envfile), observability $OBSERVABILITY"

if wanted envoy-gateway "$INSTALL_ENVOY_GATEWAY"; then
  step "Envoy Gateway $ENVOY_GATEWAY_VERSION"
  helm upgrade --install eg oci://docker.io/envoyproxy/gateway-helm \
    --version "$ENVOY_GATEWAY_VERSION" -n envoy-gateway-system --create-namespace \
    --set deployment.replicas="$EG_CONTROLLER_REPLICAS" \
    --set deployment.envoyGateway.resources.requests.cpu="$EG_CONTROLLER_CPU" \
    --set deployment.envoyGateway.resources.requests.memory="$EG_CONTROLLER_MEMORY" \
    --wait --timeout 5m
  # Retried: Envoy Gateway's webhooks can take a few seconds to answer.
  tmp=$(mktemp)
  render "$here/prereqs/gatewayclass.yaml" >"$tmp"
  retry 20 kubectl apply -f "$tmp"
  rm -f "$tmp"
fi

if wanted cert-manager "$INSTALL_CERT_MANAGER"; then
  step "cert-manager $CERT_MANAGER_VERSION"
  helm upgrade --install cert-manager oci://quay.io/jetstack/charts/cert-manager \
    --version "$CERT_MANAGER_VERSION" -n cert-manager --create-namespace \
    --set crds.enabled=true \
    --set replicaCount="${CM_CONTROLLER_REPLICAS:-1}" \
    --set resources.requests.cpu="$CM_CONTROLLER_CPU" \
    --set resources.requests.memory="$CM_CONTROLLER_MEMORY" \
    --set webhook.replicaCount="${CM_WEBHOOK_REPLICAS:-1}" \
    --set webhook.resources.requests.cpu="$CM_WEBHOOK_CPU" \
    --set webhook.resources.requests.memory="$CM_WEBHOOK_MEMORY" \
    --set cainjector.replicaCount="${CM_CAINJECTOR_REPLICAS:-1}" \
    --set cainjector.resources.requests.cpu="$CM_CAINJECTOR_CPU" \
    --set cainjector.resources.requests.memory="$CM_CAINJECTOR_MEMORY" \
    --wait --timeout 5m
  if [[ $dev_ca == 1 ]]; then
    retry 20 kubectl apply -f "$here/kind/issuers.yaml"
  fi
fi

if wanted cnpg "$INSTALL_CNPG"; then
  step "CloudNativePG $CNPG_VERSION"
  minor=${CNPG_VERSION%.*}
  kubectl apply --server-side --force-conflicts \
    -f "https://raw.githubusercontent.com/cloudnative-pg/cloudnative-pg/release-$minor/releases/cnpg-$CNPG_VERSION.yaml"
  kubectl -n cnpg-system set resources deployment/cnpg-controller-manager -c manager \
    --requests="cpu=$CNPG_OPERATOR_CPU,memory=$CNPG_OPERATOR_MEMORY"
  kubectl -n cnpg-system rollout status deployment/cnpg-controller-manager --timeout=5m
fi

# The barman-cloud plugin (backups are on by default: backup.enabled in
# values-small.yaml and values-standard.yaml). It runs beside the CNPG
# operator in cnpg-system and gets its TLS certificates from cert-manager,
# so both must be there first: when either was skipped, the one already on
# the cluster is used, and its absence stops the script here rather than
# leaving a plugin that never becomes ready.
if wanted barman-cloud "${INSTALL_BARMAN_PLUGIN:-1}"; then
  step "CloudNativePG plugin-barman-cloud v$CNPG_BARMAN_PLUGIN_VERSION"
  kubectl get crd certificates.cert-manager.io >/dev/null 2>&1 ||
    { echo "install-prereqs: plugin-barman-cloud needs cert-manager (install it, or --skip barman-cloud and set backup.enabled=false)" >&2; exit 1; }
  kubectl get crd clusters.postgresql.cnpg.io >/dev/null 2>&1 && kubectl get namespace cnpg-system >/dev/null 2>&1 ||
    { echo "install-prereqs: plugin-barman-cloud needs the CloudNativePG operator in cnpg-system" >&2; exit 1; }
  # Retried: cert-manager's webhook can take a few seconds to answer for
  # the plugin's Issuer and Certificates.
  retry 20 kubectl apply --server-side --force-conflicts -f \
    "https://github.com/cloudnative-pg/plugin-barman-cloud/releases/download/v${CNPG_BARMAN_PLUGIN_VERSION}/manifest.yaml"
  kubectl -n cnpg-system set resources deployment/barman-cloud -c barman-cloud \
    --requests="cpu=$BARMAN_PLUGIN_CPU,memory=$BARMAN_PLUGIN_MEMORY"
  kubectl -n cnpg-system rollout status deployment/barman-cloud --timeout=5m
fi

if wanted seaweedfs "$INSTALL_SEAWEEDFS"; then
  step "SeaweedFS $SEAWEEDFS_VERSION (bucket $bucket)"
  kubectl create namespace "$namespace" --dry-run=client -o yaml | kubectl apply -f -
  kubectl create namespace seaweedfs --dry-run=client -o yaml | kubectl apply -f -
  # Keep the credentials of an earlier run.
  key=$(kubectl -n "$namespace" get secret ployd-seaweedfs-s3 -o jsonpath='{.data.access-key-id}' 2>/dev/null | base64 -d || true)
  secret=$(kubectl -n "$namespace" get secret ployd-seaweedfs-s3 -o jsonpath='{.data.secret-access-key}' 2>/dev/null | base64 -d || true)
  if [[ -z $key || -z $secret ]]; then
    key=ployd$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')
    secret=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
  fi
  kubectl -n "$namespace" create secret generic ployd-seaweedfs-s3 \
    --from-literal=access-key-id="$key" --from-literal=secret-access-key="$secret" \
    --dry-run=client -o yaml | kubectl apply -f -
  config=$(printf '{"identities":[{"name":"ployd","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","Write","List","Tagging"]}]}' "$key" "$secret")
  kubectl -n seaweedfs create secret generic seaweedfs-s3-config --from-literal=s3.json="$config" \
    --dry-run=client -o yaml | kubectl apply -f -
  render "$here/prereqs/seaweedfs.yaml" | kubectl apply -f -
  kubectl -n seaweedfs rollout status deployment/seaweedfs --timeout=5m
  create_bucket() {
    local list
    list=$(kubectl -n seaweedfs exec deploy/seaweedfs -- sh -c 'echo s3.bucket.list | weed shell' 2>&1) || return 1
    grep -qw "$bucket" <<<"$list" && return 0
    kubectl -n seaweedfs exec deploy/seaweedfs -- sh -c "echo 's3.bucket.create -name $bucket' | weed shell" >/dev/null 2>&1 || return 1
    kubectl -n seaweedfs exec deploy/seaweedfs -- sh -c 'echo s3.bucket.list | weed shell' 2>&1 | grep -qw "$bucket"
  }
  retry 40 create_bucket || { echo "install-prereqs: could not create bucket $bucket" >&2; exit 1; }
fi

case $OBSERVABILITY in
  lite | full)
    if wanted observability 1; then
      step "Loki $LOKI_VERSION and Prometheus $PROMETHEUS_VERSION ($OBSERVABILITY)"
      render "$here/prereqs/observability.yaml" | kubectl apply -f -
      kubectl -n ployd-observability rollout status deployment/loki --timeout=5m
      kubectl -n ployd-observability rollout status deployment/prometheus --timeout=5m
    fi
    ;;
esac

if wanted envoy-gateway "$INSTALL_ENVOY_GATEWAY"; then
  kubectl wait --for=condition=Accepted gatewayclass/ployd --timeout=120s
fi
if [[ $dev_ca == 1 ]] && wanted cert-manager "$INSTALL_CERT_MANAGER"; then
  kubectl wait --for=condition=Ready clusterissuer/ployd-selfsigned clusterissuer/ployd-dev-ca --timeout=120s
fi
printf '\nPrerequisites for profile %s are ready in %ss.\n' "$profile" "$(( $(date +%s) - start ))"
printf 'Next: helm upgrade --install ployd charts/ployd -n %s --create-namespace -f charts/ployd/values-%s.yaml ...\n' "$namespace" "$profile"
