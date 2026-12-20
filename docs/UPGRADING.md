# Upgrading Ployd

Move one minor release at a time (0.N to 0.N+1). Apps keep serving
throughout: only the control plane (API, operator, builder) is briefly
unavailable.

## Procedure

```sh
helm upgrade ployd oci://ghcr.io/thebluefowl/charts/ployd --version <next> \
  -n ployd-system -f your-values.yaml --wait --timeout 10m
```

Do not run `kubectl apply` on the CRDs first: the operator does it.
Read the notes for the release below before upgrading.

What happens, in order:

1. **Preflight** (pre-upgrade hook, weight -10) checks the cluster.
2. **Migrations** (pre-upgrade hook Job `ployd-migrate`, weight 10) runs
   `ployd-api --migrate`. Forward only: it fails, and the upgrade stops
   with the old release untouched, when the database is at a newer schema
   version than the new release knows. Read the Job's log with
   `kubectl -n ployd-system logs job/ployd-migrate`.
3. **Workloads roll.** The new `ployd-operator` first applies the CRDs
   embedded in its release by server-side apply (field manager
   `ployd-operator`). It refuses to start, leaving the CRDs alone, if a
   CRD has objects stored in a version the new release does not define
   (a downgrade). `ployd-api`, `ployd-build` and `ployd-operator` wait for
   the schema if they start before it is ready.
4. **Edge** rolls with `maxUnavailable: 0`: a new pod is Ready before an old
   one stops.

## Why apps do not go down

`ployd-edge` serves from its in-memory route map. A new pod loads routes
from the control stream if `ployd-api` is up, else from
`routes/current.json` in object storage, else from its state dir. It never
calls the Kubernetes API or Postgres to serve a request. So a stopped API
or a running migration does not fail a request. Envoy Gateway and the app
pods are not touched by the upgrade.

Consequences for release authors:

- A migration runs while the previous release's pods still run. It must be
  backward compatible: add (expand) in one release, remove (contract) in a
  later one. Never drop or rename a column the previous release reads.
- A fresh install does not use the Job (Postgres is created by the same
  install, after pre-install hooks run): `ployd-api` migrates on start
  there, and again after an upgrade as a no-op.

## Downgrades

Not supported. Migrations are forward only, and a database or CRD newer
than the binary is refused. Restore from a backup (`docs/RESTORE.md`) to
go back.

## CRD versions and conversion webhooks

Every CRD has one version (`v1alpha1`) today, so no conversion is needed.
When a CRD gets a second version:

1. Serve a `/convert` endpoint from `ployd-operator` and a Service for it.
2. Pass the webhook (Service, port, CA bundle) to `crds.Apply`
   (`internal/operator/crds`). It sets `spec.conversion` on the multi-version
   CRDs only, and refuses a multi-version CRD without a webhook.
3. Keep the old version in `spec.versions` for a release (served, not
   stored) so objects stored in it survive; drop it from `storedVersions`
   only after a migration.

`TestEmbeddedCRDs` fails when a CRD gains a version without this.

## CI

The upgrade test (`make e2e-upgrade`, `hack/e2e-upgrade.sh`) installs the
previous release (latest `v*` tag, else `origin/main`), deploys the Vite
fixture, upgrades to the checkout under a load loop on the edge, and
fails on any failed request.

## Release notes

### Unreleased (WP-33)

- New pre-upgrade hook Job `ployd-migrate` (`migrate.enabled`).
- The operator applies its CRDs at start (`--apply-crds`); its ClusterRole
  gains get/create/patch on `customresourcedefinitions`. The `kubectl apply
  --server-side -f charts/ployd/crds` step is no longer needed.
- `ployd-edge` rolls with `maxUnavailable: 0`.
