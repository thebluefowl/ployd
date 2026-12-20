#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Installs External Secrets Operator (ESO), which Ployd needs for env vars
# that reference Vault, AWS or GCP secrets (WP-28). The operator renders
# external-secrets.io/v1 ExternalSecrets, served since ESO 0.17. Create the
# ClusterSecretStores yourself and list them in values ployd.externalSecrets.
#
#   ESO_VERSION    the chart version (default: the one the e2e tests use)
set -euo pipefail
ESO_VERSION="${ESO_VERSION:-2.15.0}"
helm repo add external-secrets https://charts.external-secrets.io --force-update >/dev/null
helm upgrade --install external-secrets external-secrets/external-secrets \
  --namespace external-secrets --create-namespace --version "$ESO_VERSION" \
  --set installCRDs=true --wait --timeout 5m
kubectl wait --for=condition=Established crd/externalsecrets.external-secrets.io \
  crd/clustersecretstores.external-secrets.io --timeout=2m
