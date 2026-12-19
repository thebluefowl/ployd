# Ployd

Ployd is an open-source, Kubernetes-native, self-hosted alternative to Vercel for JavaScript apps. Connect a GitHub repository and Ployd detects the framework, builds it without a Dockerfile, and deploys it to your own cluster, with preview deployments, custom domains, scheduled jobs, observability and multi-team access managed from one dashboard.

Status: early implementation. WP-00 (repo scaffold, CI, fake GitHub, chart skeleton) and WP-0C (shared contracts, see [contracts/](contracts/README.md)) are in place; nothing deploys yet.

## Architecture

```mermaid
flowchart LR
  dev([Developer]) -- push --> gh[GitHub<br/>App + OAuth]
  gh -- webhook --> api
  api -- deploy status,<br/>PR comments --> gh
  browser([Browser]) --> dash[web/dashboard<br/>React] -- REST --> api

  api["ployd-api (Go)<br/>REST, auth, OIDC, teams, SSE"]
  pg[(Postgres<br/>source of truth)]
  api -- SQL --> pg

  pg -- build queue --> build["ployd-build (Go)<br/>scheduler, build logs"]
  build -- one pod per build --> agent["ployd-build-agent (Go)<br/>fetch, detect, install, build"]
  agent -- runs --> sync["ployd-sync (Rust)"]
  sync -- static assets --> obj[(Object storage<br/>S3 / SeaweedFS)]
  agent -- images --> reg[(Registry)]

  pg -- outbox + NOTIFY --> op["ployd-operator (Go)<br/>rows to CRs, reconcile"]
  op -- creates --> apps["Team namespaces<br/>Node/Next.js servers,<br/>HTTP and command jobs"]
  reg --> apps

  api -- "gRPC edge stream<br/>(routes, invalidations)" --> edge
  user([End user]) -- HTTPS --> gw[Envoy Gateway<br/>cert-manager] --> edge["ployd-edge (Go)<br/>cache, compression,<br/>wake proxy"]
  edge -- read blobs --> obj
  edge -- proxy / wake --> apps
```

The Helm chart installs all of it, including Postgres (CNPG), SeaweedFS and the registry. `ployd-preflight` runs as a pre-install hook to check the cluster.

## Repository layout

```text
api/v1alpha1/          Go CRD types (stubbed; WP-01 adds codegen and validation)
contracts/             OpenAPI, edge protocol, JSON schemas, examples
internal/api/v1        generated Go API types, client and server interface
internal/edge/v1       generated Go code for the edge control stream
web/api-client/        generated TypeScript API client
cmd/ployd-api/         control-plane API (placeholder: health checks only)
cmd/ployd-edge/        edge server (internal/edgeproxy)
crates/ployd-sync/     build output uploader in Rust (hashing, compression)
internal/fakes/github  in-memory fake GitHub for tests
internal/              shared Go packages
packages/functions/    @ployd/functions (MIT, placeholder)
charts/ployd/          Helm chart skeleton
hack/                  kind cluster and repo scripts
test/e2e/              kind-based end-to-end suite
```

## Development

You need Go 1.26, Rust stable, Node 24 with pnpm, Docker, kind, kubectl and Helm.

```sh
make deps      # JS dependencies
make test      # Go, Rust and TS unit tests
make generate  # regenerate code from contracts/ (CI fails if it is stale)
make lint      # linters, helm lint and license headers
make kind-up   # local cluster: Envoy Gateway, cert-manager, SeaweedFS
make e2e       # build images, load them into kind, run test/e2e
make kind-down
```

Source files carry an SPDX header: `AGPL-3.0-only`, except the npm packages under `packages/`, which are MIT so apps can depend on them.

## Releases

Pushing a `v*` tag runs `.github/workflows/release.yml`: it builds the images for amd64 and arm64, publishes them to `ghcr.io/thebluefowl/<image>` and the chart to `oci://ghcr.io/thebluefowl/charts/ployd`, signs them with cosign (keyless, GitHub OIDC), attaches an SPDX SBOM attestation to each image, verifies all of it, and creates the GitHub Release with notes from `go run ./hack/changelog`.

Verify an image and the chart (chart versions have no `v`):

```sh
id='^https://github\.com/thebluefowl/ployd/\.github/workflows/release\.yml@refs/tags/v'
iss=https://token.actions.githubusercontent.com
cosign verify --certificate-identity-regexp "$id" --certificate-oidc-issuer "$iss" ghcr.io/thebluefowl/ployd-api:v1.0.0
cosign verify-attestation --type spdxjson --certificate-identity-regexp "$id" --certificate-oidc-issuer "$iss" ghcr.io/thebluefowl/ployd-api:v1.0.0
cosign verify --certificate-identity-regexp "$id" --certificate-oidc-issuer "$iss" ghcr.io/thebluefowl/charts/ployd:1.0.0
```

## License

Ployd is licensed under the [GNU Affero General Public License v3.0](LICENSE). The npm packages in `packages/` are [MIT](packages/LICENSE).
