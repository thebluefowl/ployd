#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# The release pipeline (WP-34). The tag workflow (.github/workflows/release.yml)
# runs it against ghcr.io with keyless cosign signing; the CI job
# release-pipeline runs the very same steps on every pull request against a
# local registry with a throwaway key pair (test/release).
#
#   hack/release/release.sh images sbom sign chart verify notes
#
# Steps, run in the order given:
#   images  build every image with docker buildx, reproducibly
#           (SOURCE_DATE_EPOCH = the commit's time, rewrite-timestamp, no
#           build-time provenance), push $REGISTRY/<name>:$VERSION, record
#           "<name> <ref>@<digest>" in $OUT/images.txt
#   sbom    an SPDX SBOM per image with syft ($OUT/sbom/<name>.spdx.json)
#   sign    cosign-sign each image digest and attach its SBOM as a signed
#           attestation (predicate type spdxjson)
#   chart   package charts/ployd as $VERSION with image.repository set to
#           $REGISTRY, push it to oci://$REGISTRY/charts and sign its digest
#   verify  cosign-verify every image tag, its SBOM attestation and the
#           chart tag, and check each tag still names the recorded digest
#   notes   release notes from conventional commits ($OUT/notes.md)
#
# Environment:
#   REGISTRY           required, e.g. ghcr.io/acme or localhost:5000/ployd
#   VERSION            required, a v-prefixed semver tag, e.g. v0.4.0
#   SIGN_MODE          keyless (default; GitHub OIDC, Fulcio and Rekor) or key
#   COSIGN_KEY         key mode: private key file (COSIGN_PASSWORD may be empty)
#   COSIGN_PUBLIC_KEY  key mode: public key file for verify
#   CERT_IDENTITY      keyless verify: the signing workflow's identity, e.g.
#                      https://github.com/acme/ployd/.github/workflows/release.yml@refs/tags/v0.4.0
#   CERT_OIDC_ISSUER   keyless verify (default https://token.actions.githubusercontent.com)
#   IMAGES             images to build (default: every image the chart runs)
#   PLATFORMS          buildx platforms (default linux/amd64)
#   OUT                output directory (default dist/release)
#   BUILDX_BUILDER     buildx builder; created with a pinned BuildKit if missing
#   NO_CACHE=1         build without the build cache
#   INSECURE_REGISTRY=1  the registry speaks plain HTTP (local rehearsal only)
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${REGISTRY:?REGISTRY is not set}"
: "${VERSION:?VERSION is not set}"
if ! [[ $VERSION =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "VERSION must be a v-prefixed semantic version (v1.2.3 or v1.2.3-rc.1), got '$VERSION'" >&2
  exit 1
fi

CHART_VERSION=${VERSION#v}
OUT=${OUT:-dist/release}
SIGN_MODE=${SIGN_MODE:-keyless}
PLATFORMS=${PLATFORMS:-linux/amd64}
IMAGES=${IMAGES:-ployd-api ployd-operator ployd-build ployd-preflight ployd-edge ployd-builder}
BUILDX_BUILDER=${BUILDX_BUILDER:-ployd-release}
# The BuildKit that builds release images, pinned by digest.
BUILDKIT_IMAGE=moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c
INSECURE_REGISTRY=${INSECURE_REGISTRY:-0}
COMMIT=$(git rev-parse HEAD)
SOURCE_URL=${SOURCE_URL:-https://github.com/${GITHUB_REPOSITORY:-thebluefowl/ployd}}
SOURCE_DATE_EPOCH=${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct HEAD)}
export SOURCE_DATE_EPOCH
REGISTRY_HOST=${REGISTRY%%/*}
mkdir -p "$OUT"

cosign_sign_flags=(--yes)
cosign_verify_flags=()
crane_flags=()
helm_push_flags=()
case $SIGN_MODE in
  keyless)
    cosign_verify_flags+=(
      --certificate-identity "${CERT_IDENTITY:?CERT_IDENTITY is not set (keyless verify)}"
      --certificate-oidc-issuer "${CERT_OIDC_ISSUER:-https://token.actions.githubusercontent.com}")
    ;;
  key)
    # A throwaway key in a rehearsal: nothing goes to the public
    # transparency log, so verify skips it too.
    cosign_sign_flags+=(--key "${COSIGN_KEY:?COSIGN_KEY is not set}" --use-signing-config=false --tlog-upload=false)
    cosign_verify_flags+=(--key "${COSIGN_PUBLIC_KEY:?COSIGN_PUBLIC_KEY is not set}" --rekor-threshold=0)
    ;;
  *) echo "SIGN_MODE must be keyless or key, got '$SIGN_MODE'" >&2; exit 1 ;;
esac
if [[ $INSECURE_REGISTRY == 1 ]]; then
  cosign_sign_flags+=(--allow-http-registry)
  cosign_verify_flags+=(--allow-http-registry)
  crane_flags+=(--insecure)
  helm_push_flags+=(--plain-http)
  export SYFT_REGISTRY_INSECURE_USE_HTTP=true
fi

log() { echo "==> $*" >&2; }

# Each line of images.txt: "<name> <repository>@<digest>".
each_image() {
  [[ -s $OUT/images.txt ]] || { echo "$OUT/images.txt is missing: run the images step first" >&2; exit 1; }
  cat "$OUT/images.txt"
}

ensure_builder() {
  if docker buildx inspect "$BUILDX_BUILDER" >/dev/null 2>&1; then return; fi
  local cfg="$OUT/buildkitd.toml"
  : >"$cfg"
  if [[ $INSECURE_REGISTRY == 1 ]]; then
    printf '[registry."%s"]\n  http = true\n  insecure = true\n' "$REGISTRY_HOST" >"$cfg"
  fi
  # network=host lets BuildKit reach a registry on the runner's localhost.
  docker buildx create --name "$BUILDX_BUILDER" --driver docker-container \
    --driver-opt network=host --driver-opt "image=$BUILDKIT_IMAGE" \
    --buildkitd-config "$cfg" >/dev/null
}

build_args_for() { # <image>
  case $1 in
    ployd-edge) echo "-f build/rust.Dockerfile --build-arg CRATE=$1" ;;
    ployd-builder) echo "-f build/builder.Dockerfile" ;;
    *)
      [[ -d cmd/$1 ]] || { echo "unknown image '$1'" >&2; return 1; }
      echo "-f build/go.Dockerfile --build-arg CMD=$1"
      ;;
  esac
}

step_images() {
  ensure_builder
  mkdir -p "$OUT/meta"
  local list="$OUT/images.txt.tmp" name args digest
  : >"$list"
  for name in $IMAGES; do
    args=$(build_args_for "$name")
    log "building $REGISTRY/$name:$VERSION ($PLATFORMS, SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH)"
    # shellcheck disable=SC2086 # $args is a list of flags
    docker buildx build --builder "$BUILDX_BUILDER" --platform "$PLATFORMS" \
      --provenance=false --sbom=false ${NO_CACHE:+--no-cache} $args \
      --build-arg "SOURCE_DATE_EPOCH=$SOURCE_DATE_EPOCH" \
      --build-arg "VERSION=$VERSION" --build-arg "COMMIT=$COMMIT" \
      --label "org.opencontainers.image.source=$SOURCE_URL" \
      --label "org.opencontainers.image.revision=$COMMIT" \
      --label "org.opencontainers.image.version=$VERSION" \
      --label "org.opencontainers.image.licenses=AGPL-3.0-only" \
      --output "type=image,name=$REGISTRY/$name:$VERSION,push=true,rewrite-timestamp=true,oci-mediatypes=true" \
      --metadata-file "$OUT/meta/$name.json" .
    digest=$(jq -r '."containerimage.digest" // empty' "$OUT/meta/$name.json")
    [[ $digest == sha256:* ]] || { echo "no digest for $name in $OUT/meta/$name.json" >&2; exit 1; }
    echo "$name $REGISTRY/$name@$digest" >>"$list"
  done
  mv "$list" "$OUT/images.txt"
  cat "$OUT/images.txt"
}

step_sbom() {
  mkdir -p "$OUT/sbom"
  local name ref
  while read -r name ref; do
    log "SBOM for $ref"
    syft scan "registry:$ref" -q -o "spdx-json=$OUT/sbom/$name.spdx.json"
  done < <(each_image)
}

step_sign() {
  local name ref sbom
  while read -r name ref; do
    sbom="$OUT/sbom/$name.spdx.json"
    [[ -s $sbom ]] || { echo "$sbom is missing: run the sbom step first" >&2; exit 1; }
    log "signing $ref"
    cosign sign "${cosign_sign_flags[@]}" "$ref"
    log "attaching the SBOM to $ref"
    cosign attest "${cosign_sign_flags[@]}" --type spdxjson --predicate "$sbom" "$ref"
  done < <(each_image)
}

# Points the packaged chart at the released images: image.repository is
# the prefix every component's image name is appended to.
set_image_repository() { # <values.yaml>
  awk -v repo="$REGISTRY" '
    /^image:/ { inimg = 1; print; next }
    inimg && /^[^ #]/ { inimg = 0 }
    inimg && !done && /^  repository:/ { sub(/repository:.*/, "repository: " repo); done = 1 }
    { print }
    END { if (!done) exit 1 }
  ' "$1" >"$1.new" && mv "$1.new" "$1"
}

step_chart() {
  local src="$OUT/chart-src" tgz digest
  rm -rf "$src" && mkdir -p "$src"
  cp -R charts/ployd "$src/ployd"
  set_image_repository "$src/ployd/values.yaml"
  helm package "$src/ployd" --version "$CHART_VERSION" --app-version "$VERSION" -d "$OUT" >&2
  tgz="$OUT/ployd-$CHART_VERSION.tgz"
  helm show values "$tgz" | grep -qx "  repository: $REGISTRY" ||
    { echo "the packaged chart does not point at $REGISTRY" >&2; exit 1; }
  log "pushing $tgz to oci://$REGISTRY/charts"
  helm push "$tgz" "oci://$REGISTRY/charts" "${helm_push_flags[@]}" >&2
  digest=$(crane digest "${crane_flags[@]}" "$REGISTRY/charts/ployd:$CHART_VERSION")
  echo "$REGISTRY/charts/ployd@$digest" >"$OUT/chart.txt"
  log "signing $REGISTRY/charts/ployd@$digest"
  cosign sign "${cosign_sign_flags[@]}" "$REGISTRY/charts/ployd@$digest"
  cat "$OUT/chart.txt"
}

# The tag must still name what was signed.
check_tag() { # <tag ref> <digest ref>
  local got
  got=$(crane digest "${crane_flags[@]}" "$1")
  [[ "${2#*@}" == "$got" ]] || { echo "$1 is $got, not the signed ${2#*@}" >&2; exit 1; }
}

step_verify() {
  mkdir -p "$OUT/verify"
  local name ref tag chart
  while read -r name ref; do
    tag="$REGISTRY/$name:$VERSION"
    check_tag "$tag" "$ref"
    log "verifying $tag"
    cosign verify "${cosign_verify_flags[@]}" "$tag" >"$OUT/verify/$name.json"
    cosign verify-attestation "${cosign_verify_flags[@]}" --type spdxjson "$ref" >"$OUT/verify/$name.sbom.json"
    # The attestation carries an SPDX document that lists packages.
    jq -er 'select(.payload) | .payload | @base64d | fromjson
      | select(.predicateType == "https://spdx.dev/Document")
      | .predicate | select((.spdxVersion | startswith("SPDX-")) and (.packages | length) > 0)
      | .spdxVersion' "$OUT/verify/$name.sbom.json" >/dev/null ||
      { echo "$ref: the SBOM attestation holds no SPDX document with packages" >&2; exit 1; }
  done < <(each_image)
  [[ -s $OUT/chart.txt ]] || { echo "$OUT/chart.txt is missing: run the chart step first" >&2; exit 1; }
  chart=$(cat "$OUT/chart.txt")
  tag="$REGISTRY/charts/ployd:$CHART_VERSION"
  check_tag "$tag" "$chart"
  log "verifying $tag"
  cosign verify "${cosign_verify_flags[@]}" "$tag" >"$OUT/verify/chart.json"
  log "every image, its SBOM and the chart verify"
}

step_notes() {
  go run ./cmd/ployd-relnotes -version "$VERSION" -to HEAD -repo "$SOURCE_URL" >"$OUT/notes.md"
  if [[ $SIGN_MODE == keyless ]]; then
    # How to check what was published: the exact identity it was signed with.
    cat >>"$OUT/notes.md" <<NOTES

### Verify

Images and the chart are signed with cosign (keyless, by this release's
workflow) and each image carries a signed SPDX SBOM:

\`\`\`sh
cosign verify $REGISTRY/ployd-api:$VERSION \\
  --certificate-identity '$CERT_IDENTITY' \\
  --certificate-oidc-issuer '${CERT_OIDC_ISSUER:-https://token.actions.githubusercontent.com}'
cosign verify-attestation --type spdxjson $REGISTRY/ployd-api:$VERSION \\
  --certificate-identity '$CERT_IDENTITY' \\
  --certificate-oidc-issuer '${CERT_OIDC_ISSUER:-https://token.actions.githubusercontent.com}'
cosign verify $REGISTRY/charts/ployd:$CHART_VERSION \\
  --certificate-identity '$CERT_IDENTITY' \\
  --certificate-oidc-issuer '${CERT_OIDC_ISSUER:-https://token.actions.githubusercontent.com}'
helm install ployd oci://$REGISTRY/charts/ployd --version $CHART_VERSION -n ployd-system --create-namespace
\`\`\`

Image digests are in images.txt and the chart's in chart.txt.
NOTES
  fi
  log "release notes in $OUT/notes.md"
}

[[ $# -gt 0 ]] || { sed -n '4,40p' "$0" >&2; exit 2; }
for step in "$@"; do
  case $step in
    images | sbom | sign | chart | verify | notes) "step_$step" ;;
    *) echo "unknown step '$step'" >&2; exit 2 ;;
  esac
done
