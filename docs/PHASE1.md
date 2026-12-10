<!-- SPDX-License-Identifier: AGPL-3.0-only -->
# Phase 1 gate

Phase 1 is done when a Next.js 14 App Router server app shaped like Finmo's
pipeline-health dashboard runs on Ployd as it runs on Vercel. Two checks
stand for that:

1. **The automated gate** (CI job `e2e-phase1`, `make e2e-phase1`), on kind,
   with a synthetic fixture of the same shape. It must be green.
2. **The manual Finmo check**, with the real app, run once by its owner with
   their consent. It is never part of CI: the app talks to real HubSpot,
   Slack and Redis.

## 1. The automated gate

`test/e2e/phase1_gate_test.go` (`TestPhase1Gate`, build tag `e2e`, runs only
with `PLOYD_E2E_PHASE1=1`) pushes `test/fixtures/next-finmo-shape` from the
fake GitHub and checks, in order:

| Subtest | What must hold |
|---|---|
| (setup) | 37 env vars imported through `POST /projects/{id}/env-vars/import`; the push builds (`listBuilds`) and `/api/health` serves the pushed marker. |
| `NextStandaloneWithStaticOnEdge` | The release is `node-server`; the environment's HTTPRoute sends `/_next/static/*` and the `public/` file to ployd-edge and the rest to the app; a `_next/static` script from the page and `public/finmo-shape.txt` answer 200. |
| `EveryRouteAnswers` | All 170 route handlers and 14 pages (`/`, the 12 sections, `/login`): health 200; routes behind the middleware (and those that check the cookie themselves) 401 without `ph_session`, 200 with it; pages 307 to `/login` without it; crons 401 without or with a wrong Bearer, 200 with `CRON_SECRET`; Slack-signed, shared-secret and Bearer webhooks 401 unsigned, 200 signed; the board-deck route returns the bundled `.pptx` (size and SHA-256). |
| `EnvVarsReachTheApp` | The app sees all 37 names (`envConfigured`), `listEnvVars` lists them and `missing` is empty. |
| `PreDeployRunsBeforeTraffic` | `[deploy] pre = "node scripts/pre-deploy.mjs"` wrote a fresh marker to the sink before the release's first pod was created, the release's first request (its readiness check) read that marker, and a `deploy.pre.finished` event was recorded. |
| `HTTPJobs` | The 10 `[[jobs]]` of ployd.toml exist as repo-defined HTTP jobs and cannot be edited through the API; `runJob` on one returns 200 from the route (which accepts only `Bearer $CRON_SECRET`); a one-minute API-defined job whose run takes 45 s runs on schedule, a run asked for while one is going is `skipped_overlap`, no two runs overlap, and runs emit `job.run.finished`. |
| `WaitUntilAcrossRedeploy` | A 50 s `waitUntil` task on the `@ployd/functions` route (`/api/ingest/notes`) and one on an unmodified `@vercel/functions` route (`/api/agent/proposals/[id]/assign`) both finish on the old pod although a redeploy (a rollback, which reuses an image, so it starts at once) began 1 s after the response; auto-deploy is resumed afterwards. |
| `FiveMinuteJobsRunOnSchedule` | `notes-poll` and `scores-sync` (`*/5`) each have a succeeded scheduled run. |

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
  `pnpm --filter @ployd/functions build && go run ./test/fixtures/gen/fixturegen -fixture next-finmo-shape`.
  `TestFinmoVendoredFunctionsIsCurrent` fails when the copy is stale (CI
  builds the package first).
- **Overlap.** A cron route holds its answer for `?holdMs=` (at most 50 s).
- **Public file.** `public/finmo-shape.txt`.

Run it locally: `make kind-up && make e2e-phase1` (about 30 minutes after
the images are built).

## 2. The manual Finmo check

For the owner of finmo-pipeline-health, on a Ployd install that passed the
gate. Run it on a copy that cannot disturb production (see "Before you
start"). Nothing below needs a change to the app's repository except adding
`ployd.toml`, which can live on a branch.

### Before you start

- The app reads and writes the same HubSpot, Upstash Redis and Slack as the
  Vercel deployment. A second copy that runs crons would double every
  scheduled write (segment tagging, base values, blocker reminders, KYB
  priority list, Sales results emails, SFF score sync). Either use a
  separate Redis database and a HubSpot sandbox token, or **disable all
  10 jobs on Ployd** (Jobs page, or `PATCH /jobs/{id}` with
  `{"enabled": false}`) before the first deploy finishes, and run only the
  harmless ones by hand.
- Ployd creates `CRON_SECRET` for the project if it is not imported. Import
  your own value so a manual run is accepted, or leave the jobs disabled.
- Upstash's free plan has a monthly traffic limit; a second copy polling it
  counts against it.

### Import

1. **Project.** Create a project from the GitHub repository (production
   branch `main`), with auto-deploy paused until the env vars are in.
2. **ployd.toml** (commit it on a branch, or on `main` when ready):

   ```toml
   [build]
   framework = "nextjs"

   [server]
   port = 3000
   health_path = "/login"      # public; the app has no health route
   route_timeout = "60s"       # the largest maxDuration (86 routes at 60, 4 at 30)
   shutdown_grace = "90s"      # waitUntil work (Slack, tl;dv, notes) runs 40 to 60 s

   [[jobs]]
   name = "refresh"
   schedule = "*/30 * * * *"
   path = "/api/cron/refresh"
   # ... one [[jobs]] per vercel.json cron, same path and schedule:
   # friday-nudge "0 4 * * 5", missing-info "0 1 * * 1",
   # data-quality "5 1 * * 1", tldv-poll "*/5 * * * *",
   # sff-scores "*/5 * * * *", blocker-reminders "30 1 * * 1-5",
   # kyb-priority "30 1 * * 1-5", sales-results-monthly "30 1 2,3 * *",
   # sales-results-weekly "30 1 * * 1,2"
   ```

   Schedules are UTC, as on Vercel. No `[deploy] pre`: the app has no
   migrations.
3. **Env vars.** Export the Production env from Vercel (`vercel env pull
   --environment=production .env.production`) and import it as `runtime`
   in the production scope (Env vars page, or `POST
   /projects/{id}/env-vars/import` with `{"dotenv": ..., "scope":
   "production", "kind": "runtime"}`). The app reads these 37 names:

   `AGENT_ADMIN_SLACK_IDS AGENT_API_TOKEN AGENT_FALLBACK_SLACK_USER_ID
   AGENT_SLACK_CHANNEL_IDS BLOCKER_REMINDERS BOARD_DECK_SHARED_DRIVE_ID
   CRON_SECRET GMAIL_OAUTH_CLIENT_ID GMAIL_OAUTH_CLIENT_SECRET
   GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET GOOGLE_SHEETS_CLIENT_EMAIL
   GOOGLE_SHEETS_PRIVATE_KEY HUBSPOT_PRIVATE_APP_TOKEN KYB_PRIORITY
   KYB_REGISTER_SHEET_ID KYB_REGISTER_TAB KYB_RFI_AI KYB_RFI_MAILBOX
   MCP_ENABLED METABASE_WEBHOOK_SECRET NEXTAUTH_SECRET NEXTAUTH_URL
   REVENUE_ROLLOUT_SHEET_ID ROUTINE_FIRE_TOKEN ROUTINE_FIRE_URL
   SALES_TOKEN_ENCRYPTION_KEY SLACK_AGENT_BOT_TOKEN SLACK_BOT_TOKEN
   SLACK_SIGNING_SECRET TLDV_API_KEY TLDV_WEBHOOK_SECRET
   TWILIO_API_KEY_SECRET UPDATE_SKILL UPSTASH_REDIS_REST_TOKEN
   UPSTASH_REDIS_REST_URL VERCEL_GIT_COMMIT_SHA`

   Change two: `NEXTAUTH_URL` to the Ployd production URL, and
   `VERCEL_GIT_COMMIT_SHA`, which Vercel sets itself (set it by hand or
   leave it unset; it only labels the build). The env page's "missing"
   list should be empty.
4. **Google sign-in.** Add `<NEXTAUTH_URL>/api/auth/callback/google` as an
   authorised redirect URI on the Google OAuth client, or sign-in fails.
5. **Deploy.** Resume auto-deploy and push, or press Redeploy. The build
   log should show the Next.js profile, the default Node LTS line (the
   repository has no `engines` or `.nvmrc`), `output: "standalone"`
   injected for the build only, and the static upload.

### What to verify

- `/login` loads; Google sign-in with a @finmo.net account lands on the
  role-based page; a non-finmo.net account is refused.
- Every menu section opens (the middleware matcher covers the pages and
  most `/api/*`); a signed-out request to a page redirects to `/login` and
  to a gated `/api/*` route answers 401.
- Static files: page scripts under `/_next/static/` and `/finmo-logo.png`
  load (served by ployd-edge).
- The board deck (`/api/analytics/board-deck`) downloads a `.pptx`: the template is read
  from disk at run time. The app's `next.config.mjs` sets
  `outputFileTracingIncludes` at the top level, where Next.js 14 ignores
  it (14 reads it under `experimental`); it works only because the tracer
  finds the `path.join(process.cwd(), ...)` read. If the deck route
  answers 500 with ENOENT, move the option under `experimental`.
- Jobs page: the 10 jobs from ployd.toml, each with its schedule and path.
  With the jobs disabled, run `refresh` once by hand (it rebuilds the
  dashboard caches): it must answer 200, which proves `Bearer CRON_SECRET`
  reached the route. Run history shows status, duration and size.
- `waitUntil`: post a note on the CRM Updates tab (`/api/ingest/notes`)
  and press Redeploy within a few seconds: the note is still processed
  (the inbox item appears), and the old pod's log shows the work finishing
  before it stops.
- Revenue Rollout, Overview and the Blocker Engine show the same numbers
  as on Vercel (same Redis caches).
- Edits stay on Vercel until the cut-over: do not change a deal from the
  Ployd copy unless it uses a sandbox.

Record the result (date, Ployd version, anything that differed) in the
Phase 1 tracking issue.
