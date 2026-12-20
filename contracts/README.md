# Ployd shared contracts

Every package in the work packages codes against the files in this
directory. They were written together in WP-0C so packages can be built in parallel. **A person approves this
directory before any wave 3 package starts.** After that, a package may *add* to a contract in its own PR (say so in
the PR body) but must never change the meaning of an existing field, rename it or remove it.

| File | What it is | Consumers |
|---|---|---|
| [`openapi.yaml`](openapi.yaml) | REST API of `ployd-api` (OpenAPI 3.0.3) | ployd-api (WP-03), dashboard (WP-09), CLI (WP-27) |
| [`edge.proto`](edge.proto) | Control stream between `ployd-api` and each `ployd-edge` replica | ployd-api (WP-03d), ployd-edge (WP-07, WP-14) |
| [`routes.schema.json`](routes.schema.json) | `routes/current.json` in object storage: the last-known-good route map | ployd-api, ployd-edge |
| [`manifest.schema.json`](manifest.schema.json) | SPA release manifest at `manifests/<release-id>.json` | ployd-sync (WP-06), ployd-edge (WP-07), ployd-build (WP-05) |
| [`events.schema.json`](events.schema.json) | Rows of the Postgres `events` table, and SSE `event` payloads | everything that emits or reacts to events |
| [`ployd.schema.json`](ployd.schema.json) | `ployd.toml`, as JSON after TOML parsing | `internal/config` (one parser for API and builder) |
| [`permissions.yaml`](permissions.yaml) | Team permissions (name, description, environment) and the three default role templates; schema [`permissions.schema.json`](permissions.schema.json) | `internal/authz` (embeds it), ployd-api (WP-03, WP-18), dashboard (WP-09) |
| [`../api/v1alpha1`](../api/v1alpha1) | CRD Go types, stubbed for WP-01 | operator (WP-04), WP-01 |
| [`examples/`](examples) | At least one valid example per contract; `contracts_test.go` validates them all | CI |

Generated code (do not edit; `make generate` rewrites it, CI fails if it is stale):

| Source | Go | Rust | TypeScript |
|---|---|---|---|
| `openapi.yaml` | `internal/api/v1` (types, client, server interface) | not needed yet | `web/api-client` |
| `edge.proto` | `internal/edge/v1` | not needed | not needed |

## Conventions used in every contract

**IDs.** Opaque strings: a type prefix, `_`, then a lowercase ULID (26 characters), e.g.
`prj_01jf3v8k2m4n6p8r0s2t4v6x8z`. Prefixes: `usr` user, `team` team, `prj` project, `env` environment, `bld` build,
`rel` release, `var` env var, `dom` domain, `job` job, `run` job run, `tok` API token, `hook` deploy hook, `evt` event,
`shr` share link, `rol` role, `dbc` external database connection, `wf` workflow, `wfr` workflow run, `alr` alert
rule (the last five added by WP-02), `dbl` link of an external database to a project (added by WP-23), `nch` notification
channel (added by WP-20 b). Clients must not parse them. Slugs (team, project) are separate, human-readable and unique where
noted.

**Kubernetes names.** A CR is named after the ID with `_` replaced by `-` (`rel-01jf...`), except `Project` CRs, which
use the project slug, and the one `PloydConfig`, named `ployd`. Every CR and every object Ployd creates carries the
labels `ployd.dev/team`, `ployd.dev/project`, `ployd.dev/environment`, `ployd.dev/release` (IDs, where they apply) and
`app.kubernetes.io/managed-by=ployd`.

**Times** are RFC 3339 in UTC. **Durations** in `ployd.toml` are Go-style strings (`"90s"`, `"10m"`); in the API they are
integer seconds with a `Seconds` suffix on the field name.

**Errors** are `{"error": {"code": "...", "message": "..."}}`; `code` is a stable snake_case string listed in
`openapi.yaml` (`Error.code`). **Pagination** is `?cursor=&limit=` and responses `{"items": [...], "nextCursor": "..."}`;
no `nextCursor` means the last page.

**Hashes.** Blobs are addressed by the lowercase hex BLAKE3-256 of their bytes (64 characters) and stored at
`blobs/<hash>` in the bucket.

## Decided 2026-12-08

The design left six choices open (UC1 to UC6). The owner decided all six on 2026-12-08; they are final and the
contracts follow them:

| Tag | Decision | Where it shows |
|---|---|---|
| `UC1` | Rollback keeps today's env values and pauses auto-deploy (production) until someone resumes | `POST /environments/{environment}/rollback`, `Project.autoDeployPaused`, `release.rolled_back` `autoDeployPaused` |
| `UC2` | **Replaced by role-based access control** (main tab, "Roles and permissions"). Who can deploy is decided by permissions, not a fixed role. Every action checks one permission, and the deploy-related ones are split by environment: `view`, `deploy:preview`, `deploy:production`, `rollback:preview`, `rollback:production`, `promote`, `secrets:preview`, `secrets:production`, `jobs:run`, `jobs:edit`, `workflows:edit`, `project:create`, `project:admin`, `members:manage`, `roles:manage`. A role is a named set of permissions on a team; a membership points at one role and may carry a project list (empty: every project). Each team is created with the Owner (every permission), Developer and Viewer (`view`) templates; since WP-18 anyone with `roles:manage` edits them and adds custom roles. Nobody can grant a permission they do not hold; a team always keeps a member with `roles:manage`; reading a secret value is never a permission, only an audited break-glass action with a reason; every role change is audited. The single source is [`permissions.yaml`](permissions.yaml); [`internal/authz`](../internal/authz) loads it (`Allow`, `ForEnvironment`, `CanGrant`, `ValidateMembers`) | `x-ployd-permission` on every operation, `/permissions`, `/teams/{team}/roles`, `Member.roleId`/`projectIds`, `Me.memberships[].permissions` |
| `UC3` | Runtime-public env (`/__ployd/env.js`) is opt-in per project (`runtime_public` kind), off by default | `Project.runtimePublicEnv`, `EnvKind`, manifest `publicEnv` |
| `UC4` | `@ployd/next-cache` deferred past Phase 1 | nothing in the contracts depends on it |
| `UC5` | Previews require team sign-in by default; a public preview is a per-project setting | `Project.protection.previews`, `edge.proto` `Protection` |
| `UC6` | One build per pod | nothing in the contracts depends on it |

## Permissions on API operations

Every operation in `openapi.yaml` carries `x-ployd-phase` and `x-ployd-permission`. `x-ployd-permission` is one of:

- a permission from [`permissions.yaml`](permissions.yaml) (also served by `GET /permissions` and listed in the
  `PermissionName` schema), e.g. `view`, `promote`, `deploy:production`;
- `<family>:{env}` for an action whose permission depends on the environment (`deploy:{env}`, `rollback:{env}`,
  `secrets:{env}`). Then `x-ployd-scope` says where `{env}` comes from: `environment` (the kind of the environment the
  operation targets or deploys to; for `POST /projects/{project}/builds` production for the production branch, else
  preview) or `env-var` (the var's scope: `production` stays production, `preview` and `branch:<name>` are preview).
  `authz.ForEnvironment` does the resolution. `x-ployd-scope` appears on no other operation;
- a special value: `public` (no session; authenticated another way, such as a webhook signature), `authenticated` (any
  signed-in user, no team permission), `platform-admin` (a user in PloydConfig `spec.platformAdmins`) or
  `break-glass` (reading a secret value: not a permission, an audited action that needs a reason).

The caller's role in the team that owns the target must grant the permission, and when the membership carries a project
list the target must be one of those projects (a limited membership has only `view` at team level; another project of
the team answers 403, while a team the caller is not in answers 404). Roles and memberships are read on every request,
so a change applies on the next one. Platform admins are
outside team roles: besides the install-level operations they have implicit full access to every team for support, and
each such use is recorded in the audit log.

| Permission | Operations |
|---|---|
| `view` | read the team, members, roles, projects, env var names, builds and logs, environments, releases, domains, jobs, events; wake a preview |
| `deploy:{env}` | `createBuild`, `cancelBuild`, `createShareLink`, `updateRelease` (pin) |
| `deploy:production` | `setAutoDeploy` |
| `deploy:preview` | `approveBuild` (fork PRs), `deleteEnvironment` (previews only) |
| `rollback:{env}` | `rollback` |
| `promote` | `promoteRelease` |
| `secrets:{env}` | `createEnvVar`, `importEnvVars`, `updateEnvVar`, `deleteEnvVar` |
| `jobs:run` / `jobs:edit` | `runJob` / `createJob`, `updateJob`, `deleteJob` |
| `project:create` | `createProject`, listing GitHub installations and repositories |
| `project:admin` | `updateProject`, `deleteProject`, `createDomain`, `deleteDomain`, `verifyDomain`, `createAlertRule`, `updateAlertRule`, `deleteAlertRule`, `createNotificationChannel`, `deleteNotificationChannel` |
| `members:manage` | `updateTeam`, `setMember` (changing an existing member's role or projects also needs `roles:manage`), `removeMember` |
| `roles:manage` | `createRole`, `updateRole`, `deleteRole` |
| `break-glass` | `revealEnvVar`: platform admins, and members holding `secrets:<the var's scope>` on its project; a reason is required, the read is audited and emits `secret.revealed` |
| `workflows:edit` | `createWorkflow`, `updateWorkflow`, `deleteWorkflow`, `runWorkflow` |

`contracts_test.go` fails if an operation lacks either extension, names a permission `permissions.yaml` does not have,
or gets `x-ployd-scope` wrong; if the `PermissionName` or `RoleTemplate` enums or the examples drift from
`permissions.yaml`; and if `permissions.yaml` fails its schema.

## Things the design leaves open, marked rather than guessed

- Preview databases per PR (open question): no API.
- Builders on a separate cluster (open question): no API.
- How `ployd-edge` checks a signed-in preview visitor is not specified in the design. `edge.proto` proposes signed
  access cookies verified offline with keys pushed down the stream (`AccessKey`); it is marked `PROPOSED` and only
  WP-14 depends on it.
- Phase 3 to 5 endpoints (command jobs beyond the basics, workflows, external
  databases, SQLite, usage and audit) are not in `openapi.yaml` yet; their packages add them.
