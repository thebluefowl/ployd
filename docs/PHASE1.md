<!-- SPDX-License-Identifier: AGPL-3.0-only -->
# Phase 1 gate

Phase 1 is done when a Next.js 14 App Router server app with the shape of a
typical internal dashboard runs on Ployd as it runs on Vercel. The gate is
one automated test (CI job `e2e-phase1`, `make e2e-phase1`), on kind, with a
synthetic fixture of that shape. It must be green.

Section 2 describes how to try Ployd with an app of your own. It is optional
and is not part of the gate.

## 1. The automated gate

`test/e2e/phase1_gate_test.go` (`TestPhase1Gate`, build tag `e2e`, runs only
with `PLOYD_E2E_PHASE1=1`) pushes `test/fixtures/next-app-shape` from the
fake GitHub and checks, in order:

| Subtest | What must hold |
|---|---|
| (setup) | 37 env vars imported through `POST /projects/{id}/env-vars/import`; the push builds (`listBuilds`) and `/api/health` serves the pushed marker. |
| `NextStandaloneWithStaticOnEdge` | The release is `node-server`; the environment's HTTPRoute sends `/_next/static/*` and the `public/` file to ployd-edge and the rest to the app; a `_next/static` script from the page and `public/app-shape.txt` answer 200. |
| `EveryRouteAnswers` | All 170 route handlers and 14 pages (`/`, the 12 sections, `/login`): health 200; routes behind the middleware (and those that check the cookie themselves) 401 without `app_session`, 200 with it; pages 307 to `/login` without it; crons 401 without or with a wrong Bearer, 200 with `CRON_SECRET`; HMAC-signed, shared-secret and Bearer webhooks 401 unsigned, 200 signed; `/api/files/sample` returns the bundled `.pptx` (size and SHA-256). |
| `EnvVarsReachTheApp` | The app sees all 37 names (`envConfigured`), `listEnvVars` lists them and `missing` is empty. |
| `PreDeployRunsBeforeTraffic` | `[deploy] pre = "node scripts/pre-deploy.mjs"` wrote a fresh marker to the sink before the release's first pod was created, the release's first request (its readiness check) read that marker, and a `deploy.pre.finished` event was recorded. |
| `HTTPJobs` | The 10 `[[jobs]]` of ployd.toml exist as repo-defined HTTP jobs and cannot be edited through the API; `runJob` on one returns 200 from the route (which accepts only `Bearer $CRON_SECRET`); a one-minute API-defined job whose run takes 45 s runs on schedule, a run asked for while one is going is `skipped_overlap`, no two runs overlap, and runs emit `job.run.finished`. |
| `WaitUntilAcrossRedeploy` | A 50 s `waitUntil` task on the `@ployd/functions` route (`/api/tasks/submit`) and one on an unmodified `@vercel/functions` route (`/api/integrations/items/[id]/sync`) both finish on the old pod although a redeploy (a rollback, which reuses an image, so it starts at once) began 1 s after the response; auto-deploy is resumed afterwards. |
| `FiveMinuteJobsRunOnSchedule` | `queue-poll` and `feed-poll` (`*/5`) each have a succeeded scheduled run. |

How the fixture supports it (all from `test/fixtures/gen`; change the
generator, never its output):

- **Pre-deploy sink.** The test runs a tiny HTTP sink, Service
  `ployd-e2e-sink:8080` in the team namespace (team pods may reach each
  other). `scripts/pre-deploy.mjs` PUTs `pre-<time>-<random>` to it;
  `lib/predeploy.ts` reads it once, on the process's first request, and
  `/api/health` reports it as `preDeploy`. Without the sink (local builds,
  the benchmark) both sides do nothing and the pre command exits 0.
  `next.config.mjs` traces the script into `.next/standalone`, so the
  command runs from the standalone directory of the release image.
- **`@ployd/functions`.** The fixture is its own repository in the fake
  GitHub, so its `file:` dependency points inside it:
  `"@ployd/functions": "file:vendor/ployd-functions"`, a copy of the built
  `packages/functions` (published files, no source maps, a trimmed
  package.json). After changing the package:
  `pnpm --filter @ployd/functions build && go run ./test/fixtures/gen/fixturegen -fixture next-app-shape`.
  `TestNextAppVendoredFunctionsIsCurrent` fails when the copy is stale (CI
  builds the package first).
- **Overlap.** A cron route holds its answer for `?holdMs=` (at most 50 s).
- **Public file.** `public/app-shape.txt`.

Run it locally: `make kind-up && make e2e-phase1` (about 30 minutes after
the images are built).

## 2. Try it with your own Next.js app

Optional, and not part of the gate. On a Ployd install that passed it:

1. **Run a copy, not production.** Point the copy only at non-production
   data: a separate database or cache, sandbox credentials for any outside
   service, and no shared queues or webhooks. A second copy that shares
   production data would repeat every scheduled write.
2. **Project.** Create a project from the repository with auto-deploy
   paused until the env vars are in.
3. **ployd.toml.** Add one (on a branch is fine). `ployd import vercel`
   writes a starting point from `vercel.json`: a `[[jobs]]` entry per cron
   (same path and schedule, UTC), `route_timeout` from the largest
   `maxDuration`, and `shutdown_grace` long enough for `waitUntil` work.
   Set `health_path` to a public route. Add `[deploy] pre` only if the app
   has migrations.
4. **Env vars.** Import a `.env` file of non-production values as `runtime`
   variables (Env vars page, or `POST /projects/{id}/env-vars/import`).
   Change the app's own URL to the Ployd one, and import your own
   `CRON_SECRET` if you want manual job runs to be accepted. The env page's
   "missing" list should be empty.
5. **Disable the jobs** (Jobs page, or `PATCH /jobs/{id}` with
   `{"enabled": false}`) before the first deploy finishes, and keep them
   disabled until you have reviewed what each one does. Run a harmless one
   by hand to check that `Bearer CRON_SECRET` reaches the route.
6. **Deploy.** Resume auto-deploy and push, or press Redeploy.

What to verify:

- Sign-in works with the Ployd URL (add its callback URL to your identity
  provider first); signed-out requests to pages redirect and gated API
  routes answer 401.
- Every page opens, and static files under `/_next/static/` and `public/`
  load (served by ployd-edge).
- Any route that reads a bundled file at run time answers (the file must
  be traced into the standalone output).
- The Jobs page lists one job per cron, with its schedule and path.
- A `waitUntil` task started just before a redeploy still finishes, and the
  old pod's log shows it finishing before the pod stops.
