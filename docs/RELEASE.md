# Releasing Ployd

Pushing a tag `vMAJOR.MINOR.PATCH` (or `vMAJOR.MINOR.PATCH-rc.N`, published
as a pre-release) runs `.github/workflows/release.yml`, which runs the steps
of `hack/release/release.sh`:

| Step | What it does |
| --- | --- |
| `images` | Builds `ployd-api`, `ployd-operator`, `ployd-build`, `ployd-preflight`, `ployd-edge` and `ployd-builder` with docker buildx and pushes `ghcr.io/<owner>/<name>:<tag>`. Builds are reproducible: base images and BuildKit are pinned by digest, `SOURCE_DATE_EPOCH` is the tagged commit's time, file times are rewritten to it, and no build-time provenance (which records the build's own times) is added. |
| `sbom` | An SPDX SBOM per image with syft. |
| `sign` | Signs each image digest with cosign, keyless: the certificate names this workflow at this tag (GitHub OIDC, Fulcio, Rekor). Each SBOM is attached as a signed attestation (`--type spdxjson`). |
| `chart` | Packages `charts/ployd` as the tag's version (without the `v`) with `image.repository` set to `ghcr.io/<owner>`, pushes it to `oci://ghcr.io/<owner>/charts` and signs its digest. |
| `verify` | Verifies every image tag, its SBOM attestation and the chart tag, and checks each tag still names the digest that was signed. The release stops here if anything does not verify. |
| `notes` | Release notes from the conventional commits (`type(scope)!: description`, `BREAKING CHANGE:` footers) since the previous `v*` tag (`cmd/ployd-relnotes`), followed by the commands to verify the release. |

The GitHub release carries the notes, `images.txt` (every image's digest),
`chart.txt`, the packaged chart and the SBOMs. New ghcr.io packages are
private until an owner makes them public once in the package settings.

The tools are pinned in `hack/release/tools.sh` (installed with
`go install`, so the Go checksum database pins their bytes too) and the
workflow's actions to exact versions.

## Verifying a release

```sh
ID='https://github.com/<owner>/ployd/.github/workflows/release.yml@refs/tags/v0.4.0'
ISSUER=https://token.actions.githubusercontent.com
cosign verify ghcr.io/<owner>/ployd-api:v0.4.0 --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"
cosign verify-attestation --type spdxjson ghcr.io/<owner>/ployd-api:v0.4.0 --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"
cosign verify ghcr.io/<owner>/charts/ployd:0.4.0 --certificate-identity "$ID" --certificate-oidc-issuer "$ISSUER"
```

## The rehearsal on every pull request

The CI job `release-pipeline` runs the same script (`make release-rehearsal`,
`test/release`) against a registry on the runner and a cosign key pair it
generates, signing with the key and without the public transparency log.
It checks that every image, SBOM attestation and the chart verify, that a
different key and an unsigned image do not, and that `ployd-api` and
`ployd-edge` rebuilt by a fresh builder with no cache have the same digests.
To run it locally:

```sh
docker run -d -p 5000:5000 registry:3.0.0
make release-rehearsal
```

Only linux/amd64 images are built (`PLATFORMS` can add more; arm64 would
build the builder image's Rust stage under emulation). The builder image installs Debian
packages with apt, so it is built the same way but is not claimed to be
reproducible across days.
