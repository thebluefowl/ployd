# Ployd

Ployd is an open-source, Kubernetes-native, self-hosted alternative to Vercel for JavaScript apps. Connect a GitHub repository and Ployd detects the framework, builds it without a Dockerfile, and deploys it to your own cluster, with preview deployments, custom domains, scheduled jobs, observability and multi-team access managed from one dashboard. The design is described in the [technical specification](https://claude.ai/artifact/Btj7Hf65QUQDz7JZnB8mTv).

Status: early implementation. Work package WP-00 (repo scaffold, CI, fake GitHub, chart skeleton) is in place; nothing deploys yet.

## Repository layout

```text
api/v1alpha1/          Go CRD types (WP-01)
contracts/             OpenAPI, edge protocol, schemas (WP-0C)
cmd/ployd-api/         control-plane API (placeholder: health checks only)
crates/ployd-edge/     edge server in Rust (placeholder)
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
make lint      # linters, helm lint and license headers
make kind-up   # local cluster: Envoy Gateway, cert-manager, SeaweedFS
make e2e       # build images, load them into kind, run test/e2e
make kind-down
```

Source files carry an SPDX header: `AGPL-3.0-only`, except the npm packages under `packages/`, which are MIT so apps can depend on them.

## License

Ployd is licensed under the [GNU Affero General Public License v3.0](LICENSE). The npm packages in `packages/` are [MIT](packages/LICENSE).
