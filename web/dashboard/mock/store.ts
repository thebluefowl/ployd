// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// In-memory stand-in for ployd-api, used only by the dev server with
// PLOYD_MOCK=1 and by the e2e tests. It follows contracts/openapi.yaml: the
// shapes come from the generated client's types, so a contract change that
// breaks the mock breaks the typecheck. Nothing here is bundled into the
// production build.
import type { Schemas } from "@ployd/api-client";

type Project = Schemas["Project"];
type Environment = Schemas["Environment"];
type Build = Schemas["Build"];
type Release = Schemas["Release"];
type EnvVar = Schemas["EnvVar"];
type LogLine = Schemas["LogLine"];
type Me = Schemas["Me"];
type Job = Schemas["Job"];
type JobRun = Schemas["JobRun"];
type GithubRepository = Schemas["GithubRepository"];

type Permission = Schemas["PermissionName"];

/** The owner template of contracts/permissions.yaml: every permission. */
export const OWNER_PERMISSIONS: Permission[] = [
  "view",
  "deploy:preview",
  "deploy:production",
  "rollback:preview",
  "rollback:production",
  "promote",
  "secrets:preview",
  "secrets:production",
  "jobs:run",
  "jobs:edit",
  "workflows:edit",
  "project:create",
  "project:admin",
  "members:manage",
  "roles:manage",
];

export type MockMe = Me;

export class MockError extends Error {
  status: number;
  code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

const ALPHABET = "0123456789abcdefghjkmnpqrstvwxyz";
let counter = 0;
export function newId(prefix: string): string {
  // Time-ordered like a ULID: 10 characters of time, 16 of counter + randomness.
  let t = Date.now();
  let time = "";
  for (let i = 0; i < 10; i++) {
    time = ALPHABET[t % 32] + time;
    t = Math.floor(t / 32);
  }
  let rest = "";
  let c = counter++;
  for (let i = 0; i < 6; i++) {
    rest = ALPHABET[c % 32] + rest;
    c = Math.floor(c / 32);
  }
  for (let i = 0; i < 10; i++) rest += ALPHABET[Math.floor(Math.random() * 32)];
  return `${prefix}_${time}${rest}`;
}

function sha(seed: string): string {
  let h = 0x811c9dc5;
  let out = "";
  for (let round = 0; out.length < 40; round++) {
    for (const ch of seed + round) h = Math.imul(h ^ ch.charCodeAt(0), 0x01000193) >>> 0;
    out += h.toString(16).padStart(8, "0");
  }
  return out.slice(0, 40);
}

const now = () => new Date().toISOString();

/** The ployd.toml every mock app ships (contracts/examples/ployd.toml, as JSON). */
const RESOLVED_CONFIG = {
  build: { framework: "vite", command: "pnpm build", output: "dist" },
  spa: { fallback: "/index.html" },
  routes: [{ source: "/api/*", destination: "https://api.acme.com/:splat" }],
  redirects: [{ source: "/old-pricing", destination: "/pricing", status: 308 }],
  headers: [
    { source: "/assets/*", cache: "public, max-age=31536000, immutable" },
    { source: "/*", values: { "X-Frame-Options": "DENY" } },
  ],
};
const DEFINED_IN_REPO = ["build.framework", "build.command", "build.output", "spa.fallback", "routes", "redirects", "headers"];

export interface StoreOptions {
  /** Delay between simulated build log lines, in ms. */
  stepMs?: number;
}

type Listener = (ev: { type: "log"; line: LogLine } | { type: "end"; status: string }) => void;

export class MockStore {
  readonly stepMs: number;
  me!: MockMe;
  mainDomain = "apps.example.com";
  installations: Schemas["GithubInstallation"][] = [];
  repos = new Map<number, GithubRepository[]>();
  projects = new Map<string, Project>();
  environments = new Map<string, Environment>();
  builds = new Map<string, Build>();
  logs = new Map<string, LogLine[]>();
  releases = new Map<string, Release>();
  envVars = new Map<string, EnvVar & { value: string; projectId: string }>();
  jobs = new Map<string, Job>();
  jobRuns = new Map<string, JobRun>();
  private listeners = new Map<string, Set<Listener>>();
  private timers = new Set<ReturnType<typeof setTimeout>>();
  private settled = new Map<string, Promise<void>>();

  constructor(opts: StoreOptions = {}) {
    this.stepMs = opts.stepMs ?? 120;
    this.seed();
  }

  /** Stops pending builds and puts the seed data back. */
  reset(): void {
    for (const t of this.timers) clearTimeout(t);
    this.timers.clear();
    this.listeners.clear();
    this.settled.clear();
    this.projects.clear();
    this.environments.clear();
    this.builds.clear();
    this.logs.clear();
    this.releases.clear();
    this.envVars.clear();
    this.jobs.clear();
    this.jobRuns.clear();
    this.seed();
  }

  get teamId(): string {
    return this.me.memberships[0].team.id;
  }

  private seed(): void {
    const team = { id: "team_01jf3v8k2m4n6p8r0s2t4v6x8z", slug: "acme", name: "Acme", namespace: "ployd-t-acme", createdAt: "2026-11-01T09:00:00Z" };
    this.me = {
      user: { id: "usr_01jf3v8k2m4n6p8r0s2t4v6x8z", name: "Dana Admin", email: "dana@acme.com", githubLogin: "dana" },
      platformAdmin: false,
      memberships: [{ team, roleId: "rol_01jf3v8q2m4n6p8r0s2t4v6x8z", roleName: "Owner", projectIds: [], permissions: [...OWNER_PERMISSIONS] }],
    };
    this.installations = [
      { id: 1001, account: "acme", accountType: "Organization" },
      { id: 1002, account: "dana", accountType: "User" },
    ];
    const names = ["admin-console", "marketing-site", "docs", "billing-api", "design-system", "status-page", "mobile-web", "internal-tools"];
    this.repos.set(
      1001,
      names.map((name, i) => ({ id: 5000 + i, owner: "acme", name, defaultBranch: "main", private: i % 3 !== 1 })),
    );
    this.repos.set(1002, [{ id: 6000, owner: "dana", name: "dotfiles-site", defaultBranch: "master", private: false }]);

    // One project that has history: two production deploys and a PR preview.
    const p = this.insertProject({ name: "Admin console", slug: "admin-console", repo: { owner: "acme", name: "admin-console", installationId: 1001 } }, "main", ".");
    const prod = this.productionOf(p.id)!;
    const t0 = Date.parse("2026-12-07T09:00:00Z");
    for (const [i, msg] of ["Add audit table", "Fix pagination on users"].entries()) {
      const b = this.insertBuild(p, "main", "push", `${msg}`, new Date(t0 + i * 3_600_000).toISOString());
      b.status = "succeeded";
      b.startedAt = b.createdAt;
      b.finishedAt = new Date(t0 + i * 3_600_000 + 14_000).toISOString();
      this.logs.set(b.id, this.scriptFor(p, b).map((l, n) => ({ ...l, seq: n + 1, at: b.createdAt })));
      this.release(p, prod, b, b.finishedAt);
    }
    prod.state = "running";
    const prBuild = this.insertBuild(p, "feature/roles", "pull_request", "Role editor", "2026-12-08T08:00:00Z");
    prBuild.pullRequest = 42;
    prBuild.status = "succeeded";
    prBuild.finishedAt = "2026-12-08T08:00:12Z";
    this.logs.set(prBuild.id, this.scriptFor(p, prBuild).map((l, n) => ({ ...l, seq: n + 1, at: prBuild.createdAt })));
    const preview: Environment = {
      id: newId("env"),
      projectId: p.id,
      kind: "preview",
      ref: { branch: "feature/roles", pullRequest: 42 },
      hostname: `${p.slug}-pr-42.${this.mainDomain}`,
      url: `https://${p.slug}-pr-42.${this.mainDomain}`,
      state: "running",
      countsTowardCap: false,
      createdAt: prBuild.createdAt,
    };
    this.environments.set(preview.id, preview);
    this.release(p, preview, prBuild, prBuild.finishedAt);
    // A fork pull request: its build waits for a member's approval.
    const forkBuild = this.insertBuild(p, "contrib/typo", "pull_request", "Fix typo in README", "2026-12-08T10:00:00Z");
    forkBuild.pullRequest = 43;
    forkBuild.fromFork = true;
    forkBuild.status = "awaiting_approval";
    this.addEnvVar(p.id, { key: "VITE_API_URL", value: "https://api.acme.com", kind: "build", scope: "production" });
    this.addEnvVar(p.id, { key: "SENTRY_DSN", value: "https://key@sentry.acme.com/4", kind: "runtime", scope: "production" });
    this.addEnvVar(p.id, { key: "PUBLIC_FEATURE_FLAGS", value: "roles,audit", kind: "runtime_public", scope: "preview" });

    // HTTP jobs: two from ployd.toml (one with history), one from the dashboard.
    const refresh = this.insertJob(p.id, { name: "refresh", type: "http", schedule: "*/30 * * * *", path: "/api/cron/refresh" }, true);
    this.insertJob(p.id, { name: "weekly-report", type: "http", schedule: "0 6 * * 5", path: "/api/cron/weekly-report" }, true);
    this.insertJob(p.id, { name: "cleanup", type: "http", schedule: "0 3 * * *", timeZone: "Asia/Singapore", path: "/api/cron/cleanup" }, false);
    const r0 = Date.parse("2026-12-08T09:00:00Z");
    for (let i = 0; i < 3; i++) {
      const started = new Date(r0 + i * 1_800_000).toISOString();
      const ok = i !== 1;
      this.insertRun(refresh, {
        status: ok ? "succeeded" : "failed",
        trigger: "schedule",
        startedAt: started,
        finishedAt: new Date(Date.parse(started) + 1_200).toISOString(),
        durationMs: 1_200,
        httpStatus: ok ? 200 : 500,
        responseBytes: ok ? 15 : 21,
        responseExcerpt: ok ? '{"refreshed":7}' : "Internal Server Error",
        error: ok ? undefined : "the app answered 500",
        attempts: ok ? 1 : 2,
      });
    }
    this.insertRun(refresh, { status: "skipped_overlap", trigger: "schedule", startedAt: new Date(r0 + 5_400_000).toISOString(), finishedAt: new Date(r0 + 5_400_000).toISOString(), durationMs: 0, error: "the previous run was still going", attempts: 0 });
  }

  // ---------------------------------------------------------------- jobs

  private insertJob(projectId: string, c: Schemas["JobCreate"], inRepo: boolean): Job {
    const j: Job = {
      id: newId("job"),
      projectId,
      name: c.name,
      type: c.type,
      schedule: c.schedule,
      timeZone: c.timeZone ?? "UTC",
      path: c.path,
      method: c.method ?? "GET",
      timeoutSeconds: c.timeoutSeconds ?? 60,
      retries: c.retries ?? (inRepo ? 1 : 0),
      enabled: true,
      definedInRepo: inRepo,
      nextRunAt: c.schedule ? new Date(Date.now() + 600_000).toISOString() : undefined,
    };
    this.jobs.set(j.id, j);
    return j;
  }

  private insertRun(j: Job, r: Omit<JobRun, "id" | "jobId">): JobRun {
    const run: JobRun = { id: newId("run"), jobId: j.id, ...r };
    this.jobRuns.set(run.id, run);
    return run;
  }

  private withLastRun(j: Job): Job {
    const last = this.listJobRuns(j.id)[0];
    return last ? { ...j, lastRun: last } : { ...j, lastRun: undefined };
  }

  listJobs(projectId: string): { items: Job[] } {
    this.project(projectId);
    const items = [...this.jobs.values()].filter((j) => j.projectId === projectId).sort((a, b) => a.name.localeCompare(b.name));
    return { items: items.map((j) => this.withLastRun(j)) };
  }

  job(id: string): Job {
    const j = this.jobs.get(id);
    if (!j) throw new MockError(404, "not_found", "No such job");
    return this.withLastRun(j);
  }

  createJob(projectId: string, c: Schemas["JobCreate"]): Job {
    this.project(projectId);
    if (c.type === "command") throw new MockError(501, "not_implemented", "command jobs are not available in this release");
    if (!/^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$/.test(c.name ?? "")) throw new MockError(400, "bad_request", "name must be lowercase letters, digits and dashes");
    if (!c.path?.startsWith("/")) throw new MockError(400, "bad_request", "path is required and must start with /");
    if (c.schedule && c.schedule.trim().split(/\s+/).length !== 5 && !c.schedule.startsWith("@")) throw new MockError(400, "bad_request", `schedule "${c.schedule}" is not a five-field cron`);
    if ([...this.jobs.values()].some((j) => j.projectId === projectId && j.name === c.name)) throw new MockError(409, "conflict", `a job named ${c.name} already exists`);
    return this.insertJob(projectId, c, false);
  }

  updateJob(id: string, u: Schemas["JobUpdate"]): Job {
    const j = this.job(id);
    const editsDefinition = Object.keys(u).some((k) => k !== "enabled");
    if (j.definedInRepo && editsDefinition) throw new MockError(409, "defined_in_repo", "this job is defined in ployd.toml: change it there (only enabled can be set here)");
    const next: Job = { ...j, ...u, lastRun: undefined };
    next.nextRunAt = next.enabled && next.schedule ? new Date(Date.now() + 600_000).toISOString() : undefined;
    this.jobs.set(id, next);
    return this.withLastRun(next);
  }

  deleteJob(id: string): void {
    const j = this.job(id);
    if (j.definedInRepo) throw new MockError(409, "defined_in_repo", "this job is defined in ployd.toml: remove it there");
    this.jobs.delete(id);
    for (const r of [...this.jobRuns.values()]) if (r.jobId === id) this.jobRuns.delete(r.id);
  }

  listJobRuns(jobId: string): JobRun[] {
    return [...this.jobRuns.values()].filter((r) => r.jobId === jobId).sort((a, b) => b.startedAt.localeCompare(a.startedAt) || b.id.localeCompare(a.id));
  }

  jobRun(id: string): JobRun {
    const r = this.jobRuns.get(id);
    if (!r) throw new MockError(404, "not_found", "No such run");
    return r;
  }

  /** Run now: a running run that succeeds a moment later (or is skipped while one is going). */
  runJob(id: string): JobRun {
    const j = this.job(id);
    if (j.type !== "http") throw new MockError(501, "not_implemented", "command jobs are not available in this release");
    const t = now();
    if (this.listJobRuns(id).some((r) => r.status === "running")) {
      return this.insertRun(j, { status: "skipped_overlap", trigger: "manual", triggeredBy: this.me.user.id, startedAt: t, finishedAt: t, durationMs: 0, error: "the previous run was still going", attempts: 0 });
    }
    const run = this.insertRun(j, { status: "running", trigger: "manual", triggeredBy: this.me.user.id, startedAt: t });
    const timer = setTimeout(() => {
      this.timers.delete(timer);
      if (!this.jobRuns.has(run.id)) return;
      this.jobRuns.set(run.id, { ...run, status: "succeeded", finishedAt: now(), durationMs: this.stepMs * 50, httpStatus: 200, responseBytes: 2, responseExcerpt: "ok", attempts: 1 });
    }, this.stepMs * 50);
    this.timers.add(timer);
    return run;
  }

  // ------------------------------------------------------------ projects

  private insertProject(c: Pick<Schemas["ProjectCreate"], "name" | "slug" | "repo">, branch: string, root: string): Project {
    const slug = c.slug ?? slugify(c.name);
    const p: Project = {
      id: newId("prj"),
      teamId: this.teamId,
      slug,
      name: c.name,
      repo: c.repo,
      productionBranch: branch,
      rootDirectory: root,
      framework: "vite",
      workload: "spa",
      nodeVersion: "24",
      preview: { mode: "pr" },
      autoDeployPaused: false,
      runtimePublicEnv: false,
      protection: { previews: true, production: false },
      runtimeMemoryMiB: 512,
      buildMemoryMiB: 4096,
      productionUrl: `https://${slug}.${this.mainDomain}`,
      definedInRepo: [...DEFINED_IN_REPO],
      createdAt: now(),
    };
    this.projects.set(p.id, p);
    const env: Environment = {
      id: newId("env"),
      projectId: p.id,
      kind: "production",
      ref: { branch },
      hostname: `${slug}.${this.mainDomain}`,
      url: p.productionUrl,
      state: "building",
      countsTowardCap: false,
      createdAt: p.createdAt,
    };
    this.environments.set(env.id, env);
    return p;
  }

  createProject(c: Omit<Schemas["ProjectCreate"], "rootDirectory"> & { rootDirectory?: string }): Project {
    const repos = this.repos.get(c.repo.installationId) ?? [];
    const repo = repos.find((r) => r.owner === c.repo.owner && r.name === c.repo.name);
    if (!repo) throw new MockError(403, "repo_not_readable", `${c.repo.owner}/${c.repo.name} is not readable with your GitHub account`);
    const slug = c.slug ?? slugify(c.name);
    if (!/^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$/.test(slug) || /-pr-\d+$/.test(slug)) throw new MockError(400, "bad_request", `"${slug}" is not a valid project slug`);
    if ([...this.projects.values()].some((p) => p.slug === slug)) throw new MockError(409, "conflict", `A project named ${slug} already exists`);
    const p = this.insertProject({ ...c, slug }, c.productionBranch ?? repo.defaultBranch, c.rootDirectory ?? ".");
    this.createBuild(p.id, { branch: p.productionBranch }, "push", "Initial deploy");
    return p;
  }

  project(id: string): Project {
    const p = this.projects.get(id);
    if (!p) throw new MockError(404, "not_found", "No such project");
    return p;
  }

  updateProject(id: string, u: Schemas["ProjectUpdate"]): Project {
    const p = this.project(id);
    if (u.rootDirectory !== undefined && p.definedInRepo.includes("build.root")) throw new MockError(400, "defined_in_repo", "build.root is set in ployd.toml");
    if (u.preview?.mode === "branch" && !u.preview.branch) throw new MockError(400, "bad_request", "preview.branch is required when mode is branch");
    if (u.name !== undefined) p.name = u.name;
    if (u.productionBranch !== undefined) p.productionBranch = u.productionBranch;
    if (u.rootDirectory !== undefined) p.rootDirectory = u.rootDirectory;
    if (u.preview) p.preview = u.preview.mode === "branch" ? { mode: "branch", branch: u.preview.branch } : { mode: u.preview.mode };
    if (u.runtimePublicEnv !== undefined) p.runtimePublicEnv = u.runtimePublicEnv;
    if (u.protection) p.protection = { ...p.protection, ...u.protection };
    if (u.runtimeMemoryMiB !== undefined) p.runtimeMemoryMiB = u.runtimeMemoryMiB;
    if (u.buildMemoryMiB !== undefined) p.buildMemoryMiB = u.buildMemoryMiB;
    return p;
  }

  setAutoDeploy(id: string, paused: boolean): Project {
    const p = this.project(id);
    p.autoDeployPaused = paused;
    return p;
  }

  productionOf(projectId: string): Environment | undefined {
    return [...this.environments.values()].find((e) => e.projectId === projectId && e.kind === "production");
  }

  // -------------------------------------------------------------- builds

  private insertBuild(p: Project, branch: string, trigger: Build["trigger"], message: string, at = now()): Build {
    const b: Build = {
      id: newId("bld"),
      projectId: p.id,
      commitSha: sha(`${p.id}${branch}${message}${at}${counter}`),
      commitMessage: message,
      branch,
      status: "queued",
      trigger,
      triggeredBy: trigger === "manual" ? this.me.user.id : (this.me.user.githubLogin ?? this.me.user.id),
      createdAt: at,
    };
    this.builds.set(b.id, b);
    this.logs.set(b.id, []);
    return b;
  }

  createBuild(projectId: string, req: { branch: string; commitSha?: string }, trigger: Build["trigger"] = "manual", message = "Redeploy"): Build {
    const p = this.project(projectId);
    const b = this.insertBuild(p, req.branch, trigger, message);
    if (req.commitSha) b.commitSha = req.commitSha;
    this.run(p, b);
    return b;
  }

  build(id: string): Build {
    const b = this.builds.get(id);
    if (!b) throw new MockError(404, "not_found", "No such build");
    return b;
  }

  cancelBuild(id: string): Build {
    const b = this.build(id);
    if (b.status !== "queued" && b.status !== "running") throw new MockError(409, "build_not_cancellable", `Build is ${b.status}`);
    this.finish(b, "cancelled");
    return b;
  }

  approveBuild(id: string): Build {
    const b = this.build(id);
    if (b.status !== "awaiting_approval") throw new MockError(409, "conflict", `Build is ${b.status}, not awaiting approval`);
    b.status = "queued";
    this.run(this.project(b.projectId), b);
    return b;
  }

  private scriptFor(p: Project, b: Build): Omit<LogLine, "seq" | "at">[] {
    return [
      { stream: "system", step: "checkout", text: `Cloning ${p.repo.owner}/${p.repo.name} at ${b.commitSha.slice(0, 7)} (${b.branch})` },
      { stream: "system", step: "checkout", text: "Detected framework: vite (from ployd.toml)" },
      { stream: "stdout", step: "install", text: "pnpm install --frozen-lockfile" },
      { stream: "stdout", step: "install", text: "Lockfile unchanged; restored node_modules from cache" },
      { stream: "stdout", step: "build", text: "> pnpm build" },
      { stream: "stdout", step: "build", text: "vite v8.4.2 building for production..." },
      { stream: "stdout", step: "build", text: "✓ 412 modules transformed." },
      { stream: "stderr", step: "build", text: "(!) Some chunks are larger than 500 kB after minification." },
      { stream: "stdout", step: "build", text: "✓ built in 3.82s" },
      { stream: "system", step: "upload", text: "Uploaded 6 new files, 38 unchanged" },
    ];
  }

  private run(p: Project, b: Build): void {
    let resolve!: () => void;
    this.settled.set(b.id, new Promise<void>((r) => (resolve = r)));
    const script = this.scriptFor(p, b);
    let i = 0;
    const tick = () => {
      if (b.status !== "queued" && b.status !== "running") return resolve();
      if (b.status === "queued") {
        b.status = "running";
        b.startedAt = now();
      }
      if (i < script.length) {
        this.emit(b, script[i++]);
        this.later(tick);
        return;
      }
      const env = this.environmentFor(p, b);
      const r = this.release(p, env, b, now());
      env.state = "running";
      this.emit(b, { stream: "system", step: "deploy", text: `Deployed ${r.id} to ${env.url}` });
      this.finish(b, "succeeded");
      resolve();
    };
    this.later(tick);
  }

  private later(fn: () => void): void {
    const t = setTimeout(() => {
      this.timers.delete(t);
      fn();
    }, this.stepMs);
    this.timers.add(t);
  }

  /** Resolves when the build has stopped (tests). */
  async settledBuild(id: string): Promise<void> {
    await this.settled.get(id);
  }

  private emit(b: Build, l: Omit<LogLine, "seq" | "at">): void {
    const lines = this.logs.get(b.id)!;
    const line: LogLine = { ...l, seq: lines.length + 1, at: now() };
    lines.push(line);
    for (const fn of this.listeners.get(b.id) ?? []) fn({ type: "log", line });
  }

  private finish(b: Build, status: Build["status"]): void {
    b.status = status;
    b.finishedAt = now();
    for (const fn of this.listeners.get(b.id) ?? []) fn({ type: "end", status });
    this.listeners.delete(b.id);
  }

  subscribe(buildId: string, fn: Listener): () => void {
    let set = this.listeners.get(buildId);
    if (!set) this.listeners.set(buildId, (set = new Set()));
    set.add(fn);
    return () => set.delete(fn);
  }

  private environmentFor(p: Project, b: Build): Environment {
    if (b.branch === p.productionBranch && !b.pullRequest) return this.productionOf(p.id)!;
    const n = b.pullRequest ?? 1;
    let env = [...this.environments.values()].find((e) => e.projectId === p.id && e.kind === "preview" && e.ref.branch === b.branch);
    if (!env) {
      env = { id: newId("env"), projectId: p.id, kind: "preview", ref: { branch: b.branch, pullRequest: n }, hostname: `${p.slug}-pr-${n}.${this.mainDomain}`, url: `https://${p.slug}-pr-${n}.${this.mainDomain}`, state: "building", countsTowardCap: false, createdAt: now() };
      this.environments.set(env.id, env);
    }
    return env;
  }

  // ------------------------------------------------------------ releases

  private release(p: Project, env: Environment, b: Build, at: string | undefined, extra: Partial<Release> = {}): Release {
    const id = newId("rel");
    const r: Release = {
      id,
      environmentId: env.id,
      buildId: b.id,
      commitSha: b.commitSha,
      source: "deploy",
      workload: "spa",
      url: `https://${p.slug}-${id.slice(-6)}.${this.mainDomain}`,
      envSnapshotHash: this.envHash(p.id),
      resolvedConfig: structuredClone(RESOLVED_CONFIG),
      pinned: false,
      current: true,
      createdAt: at ?? now(),
      createdBy: this.me.user.id,
      ...extra,
    };
    this.releases.set(r.id, r);
    env.currentReleaseId = r.id;
    b.releaseId ??= r.id;
    return r;
  }

  releaseView(r: Release): Release {
    const env = this.environments.get(r.environmentId)!;
    const p = this.projects.get(env.projectId)!;
    return { ...r, current: env.currentReleaseId === r.id, envChanged: r.envSnapshotHash !== this.envHash(p.id) };
  }

  getRelease(id: string): Release {
    const r = this.releases.get(id);
    if (!r) throw new MockError(404, "not_found", "No such release");
    return this.releaseView(r);
  }

  listReleases(envId: string): Release[] {
    this.environment(envId);
    return [...this.releases.values()]
      .filter((r) => r.environmentId === envId)
      .sort((a, b) => b.createdAt.localeCompare(a.createdAt) || b.id.localeCompare(a.id))
      .map((r) => this.releaseView(r));
  }

  pin(id: string, pinned: boolean): Release {
    const r = this.releases.get(id);
    if (!r) throw new MockError(404, "not_found", "No such release");
    r.pinned = pinned;
    return this.releaseView(r);
  }

  rollback(envId: string, releaseId: string): Release {
    const env = this.environment(envId);
    const target = this.releases.get(releaseId);
    if (!target || target.environmentId !== envId) throw new MockError(409, "release_not_in_environment", "That release is not in this environment");
    if (env.currentReleaseId === releaseId) throw new MockError(409, "conflict", "That release is already current");
    const p = this.project(env.projectId);
    const b = this.builds.get(target.buildId ?? "")!;
    // UC1: reuse the artifact and resolved config, keep today's env values.
    const r = this.release(p, env, b, now(), { source: "rollback", rolledBackFrom: target.id, commitSha: target.commitSha, resolvedConfig: structuredClone(target.resolvedConfig) });
    if (env.kind === "production") p.autoDeployPaused = true;
    return this.releaseView(r);
  }

  // -------------------------------------------------------- environments

  environment(id: string): Environment {
    const e = this.environments.get(id);
    if (!e) throw new MockError(404, "not_found", "No such environment");
    return e;
  }

  deleteEnvironment(id: string): void {
    const e = this.environment(id);
    if (e.kind === "production") throw new MockError(409, "production_environment", "Production cannot be deleted");
    e.state = "deleted";
  }

  wakeEnvironment(id: string): Environment {
    const e = this.environment(id);
    if (e.kind !== "preview" || e.state === "deleted") throw new MockError(409, "conflict", "Only a live preview can be woken");
    if (e.state === "sleeping" || e.state === "queued") e.state = "waking";
    const t = setTimeout(() => {
      this.timers.delete(t);
      if (e.state === "waking") e.state = "running";
    }, this.stepMs);
    this.timers.add(t);
    return e;
  }

  createShareLink(id: string, expiresInSeconds = 604800): { id: string; url: string; expiresAt: string } {
    const e = this.environment(id);
    if (expiresInSeconds < 300 || expiresInSeconds > 2592000) throw new MockError(400, "bad_request", "expiresInSeconds must be 300..2592000");
    const exp = new Date(Date.now() + expiresInSeconds * 1000).toISOString();
    return { id: newId("shl"), url: `https://${e.hostname}/__ployd/auth?token=v1.mock.${sha(e.id + exp)}&return=/`, expiresAt: exp };
  }

  promote(releaseId: string): Release {
    const src = this.releases.get(releaseId);
    if (!src) throw new MockError(404, "not_found", "No such release");
    const env = this.environment(src.environmentId);
    if (env.kind !== "preview") throw new MockError(409, "conflict", "Only a preview release can be promoted");
    const p = this.project(env.projectId);
    const prod = this.productionOf(p.id)!;
    const b = this.builds.get(src.buildId ?? "")!;
    const r = this.release(p, prod, b, now(), { source: "promote", rolledBackFrom: src.id, commitSha: src.commitSha, resolvedConfig: structuredClone(src.resolvedConfig) });
    return this.releaseView(r);
  }

  // ------------------------------------------------------------ env vars

  private envHash(projectId: string): string {
    const vals = [...this.envVars.values()]
      .filter((v) => v.projectId === projectId)
      .map((v) => `${v.scope}|${v.key}|${v.kind}|${v.value}`)
      .sort()
      .join("\n");
    return sha(vals).padEnd(64, "0");
  }

  private reachesBrowser(key: string, kind: EnvVar["kind"]): boolean {
    return kind === "runtime_public" || (kind === "build" && /^(VITE_|NEXT_PUBLIC_|REACT_APP_|PUBLIC_)/.test(key));
  }

  private view(v: EnvVar & { value: string; projectId: string }, reveal = false): EnvVar {
    const out: EnvVar = { id: v.id, key: v.key, kind: v.kind, scope: v.scope, reachesBrowser: this.reachesBrowser(v.key, v.kind), updatedAt: v.updatedAt, updatedBy: v.updatedBy };
    if (reveal) out.value = v.value;
    return out;
  }

  listEnvVars(projectId: string, scope?: string): { items: EnvVar[]; missing: string[] } {
    this.project(projectId);
    const all = [...this.envVars.values()].filter((v) => v.projectId === projectId);
    const items = all.filter((v) => !scope || v.scope === scope).sort((a, b) => a.key.localeCompare(b.key));
    const expected = ["VITE_API_URL", "SENTRY_DSN", "STRIPE_PUBLISHABLE_KEY"];
    return { items: items.map((v) => this.view(v)), missing: expected.filter((k) => !all.some((v) => v.key === k)) };
  }

  addEnvVar(projectId: string, c: Schemas["EnvVarCreate"]): EnvVar {
    this.project(projectId);
    if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(c.key)) throw new MockError(400, "bad_request", `${c.key} is not a valid variable name`);
    if (!/^(production|preview|branch:.+)$/.test(c.scope)) throw new MockError(400, "bad_request", `${c.scope} is not a valid scope`);
    if ([...this.envVars.values()].some((v) => v.projectId === projectId && v.key === c.key && v.scope === c.scope)) throw new MockError(409, "conflict", `${c.key} is already set for ${c.scope}`);
    const v = { id: newId("var"), projectId, key: c.key, value: c.value ?? "", kind: c.kind, scope: c.scope, updatedAt: now(), updatedBy: this.me.user.id };
    this.envVars.set(v.id, v);
    return this.view(v);
  }

  /** One var; its value only when it reaches the browser (a secret is read only through break-glass, Phase 2). */
  envVar(id: string): EnvVar {
    const v = this.envVars.get(id);
    if (!v) throw new MockError(404, "not_found", "No such variable");
    return this.view(v, this.reachesBrowser(v.key, v.kind));
  }

  updateEnvVar(id: string, u: Schemas["EnvVarUpdate"]): EnvVar {
    const v = this.envVars.get(id);
    if (!v) throw new MockError(404, "not_found", "No such variable");
    if (u.value !== undefined) v.value = u.value;
    if (u.kind !== undefined) v.kind = u.kind;
    v.updatedAt = now();
    v.updatedBy = this.me.user.id;
    return this.view(v);
  }

  deleteEnvVar(id: string): void {
    if (!this.envVars.delete(id)) throw new MockError(404, "not_found", "No such variable");
  }

  importEnvVars(projectId: string, req: { dotenv: string; scope: string; kind: EnvVar["kind"]; overwrite?: boolean }) {
    const out = { created: [] as string[], updated: [] as string[], skipped: [] as string[] };
    for (const raw of req.dotenv.split(/\r?\n/)) {
      const line = raw.trim();
      if (!line || line.startsWith("#")) continue;
      const m = /^(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$/.exec(line);
      if (!m) throw new MockError(400, "bad_request", `Cannot read line: ${line}`);
      const value = m[2].replace(/^(["'])(.*)\1$/, "$2");
      const existing = [...this.envVars.values()].find((v) => v.projectId === projectId && v.key === m[1] && v.scope === req.scope);
      if (!existing) {
        this.addEnvVar(projectId, { key: m[1], value, kind: req.kind, scope: req.scope });
        out.created.push(m[1]);
      } else if (req.overwrite) {
        this.updateEnvVar(existing.id, { value, kind: req.kind });
        out.updated.push(m[1]);
      } else out.skipped.push(m[1]);
    }
    return out;
  }
}

export function slugify(name: string): string {
  return name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 40)
    .replace(/-+$/, "");
}
