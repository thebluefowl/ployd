<!-- SPDX-License-Identifier: AGPL-3.0-only -->
# Backup and restore

Postgres is Ployd's single source of truth: every Project, Environment and
Release CR, every Gateway route and the edge's route map are rebuilt from
it. An install is therefore three things, and you need **all three** to get
it back after losing the cluster:

| What | Holds | Backed up by |
| --- | --- | --- |
| Object store (S3 bucket) | SPA files (`blobs/`, `manifests/`), `routes/current.json`, caches, the Postgres archive (`backups/postgres/`), server-app images (`registry/`, with `registry.dev.storage.objectStore`), SQLite apps' databases (`db/<project>/<environment>/`, Litestream replicas) | Bucket versioning or replication (yours) |
| Postgres | Teams, projects, builds, releases, env vars (sealed), audit | CloudNativePG: WAL archiving + scheduled base backups to the object store |
| Install key | The key every env var is sealed with | You: exported once at install and kept outside the cluster |

A SQLite app's replica path is computed from its project and environment IDs,
which Postgres keeps: restore the bucket (versioning or replication) and
Postgres, and the next pod start restores each database from `db/`. Nothing
else needs registering.

Without the install key a Postgres backup restores, but no secret env var can
be decrypted (the drill checks this). Without the object store no SPA serves.

## Setting it up

**Backups are on by default** in both install profiles
(`values-small.yaml`, `values-standard.yaml`: `backup.enabled: true`, WAL
archived continuously, a base backup at 03:00 every night and one right
after install, kept 30 days, to `s3://<storage.bucket>/backups/postgres/ployd-pg`).
What is left to you: export the install key once (below), and in
production point `backup.objectStore` at a second bucket or account and
turn on versioning or replication for the object store.

`hack/install-prereqs.sh` installs what backups need: the CloudNativePG
operator, then its
[barman-cloud plugin](https://github.com/cloudnative-pg/plugin-barman-cloud)
v0.6.0 in `cnpg-system`, after cert-manager (the plugin's TLS certificates
come from it; the script stops if cert-manager or CloudNativePG is
missing). Bringing your own CloudNativePG? Install the plugin beside its
operator (`--skip cnpg` keeps the plugin step), or turn backups off with
`--set backup.enabled=false` (and `--skip barman-cloud`).

The install refuses to go on without the plugin: against a cluster that
runs CloudNativePG but lacks the plugin's API, the chart fails with that
reason; and the preflight check `backup-plugin` fails when the plugin's
CRD or its Service (label `cnpg.io/pluginName=barman-cloud.cloudnative-pg.io`)
is missing, since a Cluster that names an absent plugin never starts. With
`postgres.mode: dev` and backups on it warns (nothing can be backed up);
with `external` it is skipped.

### Postgres on CloudNativePG

The settings, with the profiles' values:

```yaml
# values
postgres:
  mode: cnpg            # Cluster "ployd-pg"; components read Secret ployd-pg-app (uri)
  cnpg:
    instances: 3        # production: 3 (one primary, two replicas)
    storage: { size: 20Gi, storageClass: "" }
backup:
  enabled: true
  schedule: "0 0 3 * * *"   # six fields, seconds first: 03:00 daily
  retention: 30d            # base backups and WAL kept
  serverName: ployd-pg      # the archive's folder
  objectStore:
    path: ""                # default s3://<storage.bucket>/backups/postgres
    endpoint: ""            # default storage.endpoint
    existingSecret: ""      # default the storage Secret; none: the pod's IAM role
  sidecar:                  # the plugin's sidecar in every Postgres pod
    resources:              # small: 50m / 128Mi (limit 1Gi); standard: 100m / 256Mi (2Gi)
      requests: { cpu: 50m, memory: 128Mi }
```

The sidecar's requests count in the small profile's idle footprint
(`charts/ployd/footprint/small.json`, with the plugin's own pod from
`hack/prereqs/small.env`); CI's `e2e-install-small` installs the profile
with backups on and checks the ScheduledBackup and that the first WAL
segment lands in the object store.

The chart renders a barman-cloud `ObjectStore` (`ployd-pg-backup`), WAL
archiving on the Cluster (`plugins[].isWALArchiver`) and a `ScheduledBackup`
(`ployd-pg-scheduled`). The settings are mirrored into `PloydConfig`
`spec.backup` for the admin area. On kind: `KIND_CNPG=1 make kind-up`.

Prefer a bucket (or at least an account) other than the one Ployd serves
from for `backup.objectStore.path` in production, so one leaked key or one
bad lifecycle rule cannot take both. With an **external Postgres**
(`postgres.url`) use that database's own backups; `backup.*` only fills
`PloydConfig`.

Check a backup by hand:

```sh
kubectl -n ployd-system get scheduledbackups,backups.postgresql.cnpg.io
kubectl -n ployd-system get cluster ployd-pg -o jsonpath='{.status.conditions}'   # ContinuousArchiving=True
```

### The object store

- **Versioning** (`storage.versioning: true`): a hook Job turns on bucket
  versioning, so an overwritten or deleted object comes back from its
  previous version. SeaweedFS 4.x and S3 implement it; for a store that
  does not (the Job then fails the install), use its replication instead.
  Add a lifecycle rule that expires noncurrent versions after your
  retention, or the bucket grows with every garbage-collected blob.
- **Replication**: the bundled single-node SeaweedFS (`small`) is one copy.
  Production installs should use cloud object storage, or SeaweedFS with
  replication (`-defaultReplication=001` or more) and its `filer.sync` to a
  second site.

### The install key

At the first `helm install` the chart generates the key and NOTES tells you
to export it. Do it once, and again after every key rotation:

```sh
hack/export-install-key.sh -n ployd-system -r ployd > ployd-install-key.yaml
# store it in a password manager or vault, OUTSIDE the cluster, then:
shred -u ployd-install-key.yaml
```

The file is a Secret manifest carrying Helm's ownership metadata, so a later
install adopts it. Its header names the current key id. With a GitOps tool
that renders with `helm template` (no `lookup`), set `secrets.installKey` or
`secrets.installKeyExistingSecret`, or each sync generates a new key.

### Images

Server apps (node-server) run images from the registry. The bundled
registry (`registry.mode: dev`) keeps them on a PVC by default, which is
lost with the cluster: a restored server app then has no image until it is
deployed again. Keep them in the object store with the rest:

```yaml
registry:
  dev:
    storage:
      objectStore: true   # images under s3://<storage.bucket>/registry/
```

An external registry (`registry.mode: external`) is backed up by its owner.
The restore drill runs with images in the object store.

## Restoring into a new cluster

Order matters: object store, Postgres, install key, then `helm install`.

1. **Object store.** Make the bucket reachable from the new cluster with its
   contents (it usually survived on its own; otherwise restore it from its
   replica or versions). Nothing is written to it yet.
2. **Cluster prerequisites.** Gateway API + Envoy Gateway, cert-manager and
   your issuer, CloudNativePG and the barman-cloud plugin, as at install.
   Apply the CRDs of the chart version you install:
   `kubectl apply --server-side -f charts/ployd/crds` (Helm only installs
   them on a first install and never updates them on upgrade).
3. **Install key.** Before the chart:

   ```sh
   kubectl create namespace ployd-system
   kubectl create -f ployd-install-key.yaml   # not apply: it would copy the key into an annotation
   ```

4. **Postgres and Ployd: `helm install` with restore values.** Use the same
   values as the lost install, plus:

   ```yaml
   restore:
     enabled: true
     serverName: ployd-pg          # the LOST install's backup.serverName
     targetTime: ""                # or an RFC 3339 time for point-in-time
   backup:
     serverName: ployd-pg-2026-12  # NEW: CNPG refuses to archive into a non-empty folder
   secrets:
     installKeyId: k1              # the id in the exported file's header
   ```

   ```sh
   helm install ployd charts/ployd -n ployd-system -f my-values.yaml -f restore-values.yaml
   kubectl -n ployd-system wait cluster/ployd-pg --for=condition=Ready --timeout=15m
   ```

   CloudNativePG bootstraps `ployd-pg` by recovery from the archive (base
   backup plus WAL up to the last archived segment or `targetTime`) and
   creates `ployd-pg-app`; the components start once it exists. Keep the
   restore values on later upgrades of this install (they only act when the
   Cluster is created).
5. **The reconciler rebuilds the CRs.** `ployd-operator` runs a full
   Postgres-to-CR resync at start: Projects, Environments, Releases, the
   Gateway, the wildcard Certificate and the HTTPRoutes come back without
   any manual step. `ployd-api` serves the edge its route map from Postgres,
   and the edge serves every SPA from the object store.
6. **Check.**

   ```sh
   kubectl get projects.ployd.dev,environments.ployd.dev -A
   curl -sI https://<project>.<main-domain>/
   ```

   Then point DNS at the new Gateway's address if it changed.

### What is not restored

- **Images** of server apps built into the bundled in-cluster registry
  (`registry.mode: dev`) live on that registry's volume and are lost with
  the cluster; redeploy those projects (or use an external registry, which
  survives). SPAs are unaffected: they are in the object store.
- Builds that were running are lost; push again.
- Anything changed after the last archived WAL segment (normally seconds).

## The drill

`test/e2e/restore_test.go` (CI job `e2e-restore`, `make e2e-restore`)
installs with `postgres.mode: cnpg`, backups and bucket versioning on, deploys
the fixtures, sets env vars, exports the install key, takes a backup,
**deletes the kind cluster**, creates a new one, restores in the order above
and checks that every app serves, the CRs were rebuilt, the API can open
every env var, the restored values match, and that a different install key
opens none of them. SeaweedFS runs as a Docker container outside kind
(`KIND_S3_HOST`, `hack/kind/s3-host.sh`) so its data survives the cluster.

```sh
KIND_CNPG=1 KIND_S3_HOST=ployd-s3 make kind-up kind-load
make e2e-restore
```
