# Installing Ployd

One `helm install` puts Ployd on any conformant Kubernetes cluster (1.31 or
later). The chart runs Ployd's own control plane (ployd-api with the
dashboard, ployd-operator, ployd-build, ployd-edge); the operators and stores
it builds on are **prerequisites**, installed once per cluster by
`hack/install-prereqs.sh` or brought by you.

## Profiles

Two profiles size everything for a kind of install. Pick one with
`-f charts/ployd/values-<profile>.yaml` and add your install-time values.

|                        | `small` (`values-small.yaml`)   | `standard` (`values-standard.yaml`)       |
| ---------------------- | ------------------------------- | ----------------------------------------- |
| Cluster                | 3 nodes of 4 vCPU / 16 GiB      | 3+ nodes, plus a builder pool (taint `ployd.dev/builder=true:NoSchedule`, local NVMe) |
| Control plane replicas | 1 of each                       | 2 of each (operator leader-elected)       |
| Postgres               | CloudNativePG, 1 instance       | CloudNativePG, 3 instances                |
| Object store           | bundled SeaweedFS (one copy)    | your cloud bucket (`storage.endpoint`)    |
| Observability          | `lite` (7 days)                 | `full` (14 days of logs, 30 of metrics)   |
| TLS                    | any cert-manager issuer         | ACME DNS-01 on Cloudflare                 |
| Server app minimum     | 1 replica in production         | 2 replicas in production                  |
| Preview cap            | 5                               | 20                                        |
| Idle requests          | **at most 2.5 vCPU and 6 GiB**  | about twice small                         |

### The small profile's floor

The idle footprint of `small` (what Ployd and the bundled prerequisites
request with no build running and no app deployed) must stay within
**2.5 vCPU and 6 GiB**. The committed baseline
[`footprint/small.json`](footprint/small.json) lists every part; today it is
about 1.4 vCPU and 2.7 GiB:

| Part                                   | CPU   | Memory |
| -------------------------------------- | ----- | ------ |
| ployd-api + dashboard                  | 100m  | 256Mi  |
| ployd-operator                         | 100m  | 128Mi  |
| ployd-build (scheduler; build pods are 0 when idle) | 50m | 64Mi |
| ployd-edge                             | 100m  | 128Mi  |
| Postgres (CloudNativePG, 1 instance)   | 250m  | 512Mi  |
| CloudNativePG operator                 | 100m  | 128Mi  |
| Envoy Gateway + Envoy proxy            | 210m  | 288Mi  |
| cert-manager (3 pods)                  | 100m  | 192Mi  |
| SeaweedFS                              | 100m  | 256Mi  |
| Loki + Prometheus (`lite`)             | 250m  | 768Mi  |

Two checks hold it there:

- `go test ./test/footprint` (CI job *Chart install profiles and idle
  footprint*) adds up `helm template -f values-small.yaml` and
  `hack/prereqs/small.env`, and fails when the total passes the floor or
  grows more than 10% over the baseline.
- The e2e job `e2e-install-small` installs the profile on a 3-node kind
  cluster, requires it to be Ready in under 5 minutes, and applies the same
  two limits to the requests of the live pods (every namespace except
  kind's own and `ployd-builds`).

When growth is intended, run `make footprint-baseline`, keep it within the
floor, and commit `footprint/small.json` with the change.

## Prerequisites

| Dependency      | Needed for                                  | Bundled by `install-prereqs.sh`     | Bring your own                                         |
| --------------- | ------------------------------------------- | ----------------------------------- | ------------------------------------------------------ |
| Envoy Gateway   | the Gateway API implementation (all traffic) | chart v1.10.0 + GatewayClass `ployd` | any Gateway API implementation: `gateway.className`   |
| cert-manager    | the wildcard certificate                     | chart v1.21.3                       | an existing install: `gateway.issuer` / `gateway.acme` |
| CloudNativePG   | `postgres.mode: cnpg`                        | operator 1.27.0                     | `postgres.mode: external`                              |
| barman-cloud    | backups (`backup.enabled`, on in both profiles) | plugin-barman-cloud v0.6.0 (after cert-manager) | beside your CNPG operator, or `backup.enabled: false` |
| SeaweedFS       | object storage (SPA files, caches, backups)  | one process, one volume (small only) | any S3 API: `storage.endpoint` + credentials          |
| Registry        | server app images (WP-13)                    | in the chart (`registry.mode: dev`) | `registry.mode: external`                              |
| Loki            | log history (`observability: lite / full`)   | single binary                       | `observability.level: external` + `lokiURL`            |
| Prometheus      | metrics, usage (`lite / full`)               | one server                          | `observability.level: external` + `prometheusURL`      |

Why prerequisites and not subcharts: Envoy Gateway, cert-manager and
CloudNativePG are cluster-wide operators with their own CRDs, which Helm
does not upgrade from a subchart and which a cluster can only run once.
Many clusters already run one or more of them, and each has its own upgrade
cadence. Keeping them outside the chart lets `helm upgrade` of Ployd touch
only Ployd, and lets the preflight (WP-31) check the versions it finds.
SeaweedFS, Loki and Prometheus are small, fixed manifests here
(`hack/prereqs/*.yaml`) so their sizes are exactly the profile's.

```sh
hack/install-prereqs.sh --profile small            # everything
hack/install-prereqs.sh --profile small --skip cert-manager,envoy-gateway
hack/install-prereqs.sh --profile standard --observability external
```

Sizes and what to install are in `hack/prereqs/<profile>.env`; versions can
be overridden with `ENVOY_GATEWAY_VERSION`, `CERT_MANAGER_VERSION`,
`CNPG_VERSION`, `CNPG_BARMAN_PLUGIN_VERSION`, `SEAWEEDFS_VERSION`, `LOKI_VERSION`, `PROMETHEUS_VERSION`.
The script is safe to run again. With SeaweedFS it generates S3 credentials
once, keeps them in the Secret `ployd-seaweedfs-s3` (in `ployd-system`; the
small profile reads it through `storage.existingSecret`) and creates the
bucket.

## Install

```sh
hack/install-prereqs.sh --profile small
helm upgrade --install ployd charts/ployd -n ployd-system --create-namespace \
  -f charts/ployd/values-small.yaml -f my-install.yaml
```

### Install-time values

Put these in `my-install.yaml` (or pass them with `--set`):

| Value | What it is |
| ----- | ---------- |
| `ployd.mainDomain` | Projects get `<project>.<mainDomain>`; point a wildcard DNS record at the Envoy Service. Empty: custom domains only, no previews. |
| `ployd.previewDomain` | Optional separate domain for previews. |
| `ployd.imageRegistries` | Registries (host, or host/path prefix) projects may deploy prebuilt images from (`[image]` in ployd.toml). Empty refuses image projects. |
| `ployd.chartRegistries` | OCI registries (host, or host/path prefix) helm projects may pull a chart from (`[helm]` in ployd.toml). Empty refuses chart references; charts in the repository need no entry. |
| `ployd.storageClass` | StorageClass of stateful workloads' volumes (`[stateful]` in ployd.toml). Empty uses the cluster default. |
| `ployd.platformAdmins` | Emails or GitHub logins of the install's admins (required). |
| `ployd.maxPreviews` | The preview cap (small 5, standard 20). |
| `gateway.acme.enabled`, `.email` | Let's Encrypt with DNS-01 on Cloudflare (on in standard). |
| `gateway.acme.cloudflareApiToken` | A Cloudflare API token with Zone:DNS:Edit on the main (and preview) zone, or `gateway.acme.existingSecret` naming a Secret with key `api-token` in cert-manager's namespace. |
| `gateway.issuer` | Another cert-manager issuer instead of ACME. |
| `github.appId`, `github.appSlug` | Your GitHub App. |
| `github.privateKey`, `github.webhookSecret` | The App's private key (PEM) and webhook secret, or `github.existingSecret` with keys `app-private-key`, `webhook-secret`, `client-secret`. |
| `github.clientId`, `github.clientSecret` | The App's OAuth credentials (sign-in with GitHub). |
| `api.publicURL` | Where people reach the dashboard, e.g. `https://ployd.example.com`. |
| `storage.endpoint`, `.bucket`, credentials | Required in standard: your S3-compatible bucket (`storage.accessKeyId` / `secretAccessKey` or `storage.existingSecret`). Static keys only: IAM roles for service accounts (IRSA) are not supported. |

The chart refuses values that cannot work (for example a missing
`storage.endpoint`, `postgres.mode: external` without a DSN, the standard
profile on the dev Postgres, or, with a profile, `dev.bootstrapToken`,
`fakeGithub.enabled` and `api.insecureCookies`) with a message naming the
value. Missing storage keys, a missing GitHub App and the bundled registry on
the standard profile are NOTES warnings.

### Postgres

`postgres.mode` decides where the control plane's database runs and which
Secret every component reads `PLOYD_DATABASE_URL` from:

| Mode       | Database | Secret (key) |
| ---------- | -------- | ------------ |
| `cnpg`     | the CloudNativePG Cluster `ployd-pg` (`templates/postgres-cnpg.yaml`, WP-32; sized by `postgres.cnpg`) | `ployd-pg-app` (`uri`), made by CloudNativePG |
| `external` | your Postgres 16+ | `postgres.external.existingSecret` (`postgres.external.key`, default `uri`); or `postgres.url`, stored in `ployd-database` (`url`) |
| `dev`      | one pod with an emptyDir (kind and throwaway installs) | `ployd-database` (`url`) |

Values files from before `postgres.mode` keep working: an empty mode is
`dev` when `postgres.dev.enabled` is true and `external` otherwise.

### Observability

`observability.level`: `off` (live logs from the Kubernetes API, current
metrics from metrics-server, no history), `lite` (bundled Loki and
Prometheus, 7 days), `full` (14 days of logs, 30 of metrics) or `external`
(`observability.lokiURL` / `prometheusURL` point at a stack you run). The
level and the two URLs reach ployd-api and ployd-build as
`PLOYD_OBSERVABILITY_LEVEL`, `PLOYD_LOKI_URL` and `PLOYD_PROMETHEUS_URL`.
Pass the same level to `install-prereqs.sh --observability`.

Logs (WP-20 a): for `lite`, `full` and `external` with a `lokiURL`, an OTel
Collector DaemonSet (`observability.collector`, image pinned) tails the
containers of the team namespaces (`ployd-t-*`; build logs go through
ployd-build) and pushes to Loki's OTLP endpoint (`<lokiURL>/otlp`). It reads
`/var/log/pods` through a hostPath volume as root, so the release namespace
must allow that. Pods get the labels `ployd_team`, `ployd_project`,
`ployd_environment` and `ployd_release` in Loki (from the pods' `ployd.dev/*`
labels); the pod name and stream are structured metadata. The bundled Loki is
configured so; an external Loki needs
`limits_config.otlp_config.resource_attributes` with `ignore_defaults: true`
and an `index_label` action for `ployd.team`, `ployd.project`,
`ployd.environment` and `ployd.release` (see `hack/prereqs/observability.yaml`).
`GET /environments/{id}/logs` and `.../logs/stream` read Loki; with `off`
they read the pods' logs from the Kubernetes API.

Log retention: the bundled Loki keeps what the level says (lite 7 days, full
14); install with `LOGS_RETENTION_DAYS=<n>` to change that. ployd-api never
shows logs older than `retention.logsDays` of the PloydConfig (admin area),
so lower it there to hide history sooner.

External endpoints with authentication (WP-28): put the credentials in a
Secret in the release namespace and name it in `observability.auth`:
`type: bearer` reads key `token`, `type: basic` reads `username` and
`password`, and `ca: true` also trusts the PEM CA in key `ca.crt`. ployd-api
(`PLOYD_OBSERVABILITY_TOKEN`, `_USERNAME`, `_PASSWORD`, `_CA_FILE`, read by
`internal/obsauth` for every external endpoint) sends them with its Loki
queries and tail, and the collector's OTLP exporter uses them
(`bearertokenauth` or `basicauth` extension, `tls.ca_file`). One credential
serves both the Loki and the Prometheus URL.

### External secrets (WP-28)

An environment variable can reference a secret in Vault, AWS Secrets Manager
or GCP Secret Manager instead of holding a value:
`{"key": "DB_PASSWORD", "kind": "runtime", "scope": "production", "external":
{"store": "vault", "key": "kv/app/db", "property": "password"}}`. It needs
[External Secrets Operator](https://external-secrets.io) (ESO 0.17 or later,
`hack/install-external-secrets.sh`) and a store you create. Only stores listed
in `ployd.externalSecrets.allowedStores` (`name`, `kind` ClusterSecretStore or
SecretStore) can be referenced: ployd-api refuses others, and so does the
operator. Without ESO installed, an environment with external variables does
not deploy and its `Ready` condition says why (`ExternalSecretsUnavailable`);
the release that serves keeps serving.

For such an environment the operator renders an ExternalSecret
`<environment>-ext` (refreshing every minute) in the team namespace; ESO fills
the Secret of the same name, which the pods read after the env Secret. The
pod template carries a hash of that Secret's data
(`ployd.dev/external-env-hash`), checked every 30 seconds: a rotated value
rolls the pods, an unchanged one does not. External variables are runtime
only (not for builds), apply to server apps, and an environment may use one
store.

Metrics and alerts (WP-20 b): `GET /environments/{id}/metrics?series=` offers
a fixed set of named series (`requests`, `errors`, `error_rate`,
`latency_p50`, `latency_p95`, `cpu`, `memory`); ployd-api builds the PromQL
itself, scoped to the environment, and callers never send any. Request, error
and latency series come from ployd-edge's per-environment metrics
(`ployd_edge_environment_*{environment}`), so they cover what the edge serves
(static sites, previews, protected apps); a production server app the Gateway
routes straight to its Service has CPU and memory only. CPU and memory come
from cAdvisor, by the team namespace and the environment's pod names. With
`off` only `cpu` and `memory` answer, one point from metrics-server.

Alert rules (a named series, a threshold, a duration, a severity and channels)
are rows in Postgres. ployd-operator writes the enabled ones into the
ConfigMap `ployd-alert-rules` in `ployd-observability` (the bundled Prometheus
is the plain server, so there is no PrometheusRule CRD: it mounts that
ConfigMap as a rule file, runs with `--web.enable-lifecycle`, and the operator
asks it to reload; the kubelet needs up to about 2 minutes to show a change in
the pod). Prometheus sends firing and resolved alerts to ployd-api
(`POST /api/v2/alerts`, the one Alertmanager endpoint it needs), which writes
`alert.fired` / `alert.resolved` events and notifies the rule's channels: email
(needs `observability.smtp.addr`), Slack incoming webhooks and webhooks (called
through the outbound guard, so private addresses are refused). No Alertmanager
runs. With `external`, load `ployd-alert-rules` into your Prometheus (or copy
it into a PrometheusRule) and point its `alerting` at
`ployd-api.<namespace>.svc:80` with `authorization.credentials` set to the
token in Secret `ployd-alert-token` (key `token`, release namespace; the chart
generates it, or set `secrets.alertToken`): ployd-api answers 401 to any other
request and serves the receiver only when the token is set. For lite and full
the chart copies the Secret into `ployd-observability`, where the bundled
Prometheus reads it, and a NetworkPolicy there lets only the release namespace
and that namespace reach Prometheus (including its unauthenticated `/-/reload`
and `/-/quit`; enforced by CNIs that support NetworkPolicy). A rule fires within about 3 minutes of its
series crossing the threshold (30 s scrape and evaluation, a 2 minute rate
window and the rule's `forSeconds`).

### The install key

The Secret `ployd-install-key` encrypts every environment variable. It is
kept when the release is uninstalled; export it once and store it outside
the cluster (see the backup and restore runbook, docs/RESTORE.md).

The chart generates the key, the edge token and the GitHub webhook secret
(when not given) and keeps them across `helm upgrade` by reading the live
Secret with `lookup`. `lookup` returns nothing under `helm template`, so
**GitOps tools that render with `helm template` (Argo CD, Flux with
post-rendering, `helm template | kubectl apply`) would generate new values on
every sync, and a new install key makes every stored env var unreadable.**
With such a tool set `secrets.installKey` (and `secrets.edgeToken`,
`github.webhookSecret`), or create the key Secret yourself and name it in
`secrets.installKeyExistingSecret` (keys: one file per id with the key in
base64, and `current` naming the id to seal with; `hack/export-install-key.sh`
writes this layout). Changing `secrets.installKeyId` keeps the keys of earlier
ids in the Secret (through `lookup`); with an existing Secret you manage that
yourself.

### Upgrading

`helm upgrade` is all it takes: a pre-upgrade hook Job migrates Postgres
(forward only) and the operator applies the CRDs itself. See
[docs/UPGRADING.md](../../docs/UPGRADING.md) for the procedure, what runs
in which order and the per-release notes.

## Trying it on kind

```sh
make kind-up-small        # 3-node kind cluster + hack/install-prereqs.sh --profile small --dev-ca
make e2e-install-small    # builds and loads the images, installs, checks Ready and the footprint
```

`hack/kind/values-small-kind.yaml` adds only what kind needs on top of the
profile (local images, the dev CA, the fake GitHub). The everyday e2e suite
(`make kind-up && make e2e`) uses `values-kind.yaml` on one node instead.
