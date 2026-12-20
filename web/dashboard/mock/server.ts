// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Node HTTP handler serving /api/v1 from a MockStore, per
// contracts/openapi.yaml (paths, status codes, error shape, cursor
// pagination, the build log SSE stream). Plus /__mock/* controls for tests.
import type { IncomingMessage, ServerResponse } from "node:http";

import { AdminMock } from "./admin.ts";
import { MockDatabases } from "./databases.ts";
import { MockDomains } from "./domains.ts";
import { MockError, MockStore, OWNER_PERMISSIONS } from "./store.ts";
import { MockWorkflows } from "./workflows.ts";

const SESSION = "ployd_session";

type Handler = (ctx: Ctx) => unknown;
interface Ctx {
  req: IncomingMessage;
  res: ServerResponse;
  params: Record<string, string>;
  query: URLSearchParams;
  body: unknown;
}

function json(res: ServerResponse, status: number, body?: unknown): void {
  res.statusCode = status;
  if (body === undefined) {
    res.end();
    return;
  }
  res.setHeader("content-type", "application/json");
  res.end(JSON.stringify(body));
}

function page<T>(items: T[], query: URLSearchParams): { items: T[]; nextCursor?: string } {
  const start = Number(query.get("cursor") ?? "0") || 0;
  const limit = Math.min(Math.max(Number(query.get("limit") ?? "50") || 50, 1), 200);
  const slice = items.slice(start, start + limit);
  return start + limit < items.length ? { items: slice, nextCursor: String(start + limit) } : { items: slice };
}

async function readBody(req: IncomingMessage): Promise<unknown> {
  if (req.method === "GET" || req.method === "HEAD") return undefined;
  const chunks: Buffer[] = [];
  for await (const c of req) chunks.push(c as Buffer);
  const text = Buffer.concat(chunks).toString("utf8");
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    throw new MockError(400, "bad_request", "Body is not JSON");
  }
}

function hasSession(req: IncomingMessage): boolean {
  return (req.headers.cookie ?? "").split(/;\s*/).some((c) => c.startsWith(`${SESSION}=`));
}

export function createMockHandler(store: MockStore) {
  const routes: { method: string; path: string; pattern: RegExp; keys: string[]; handler: Handler; open?: boolean }[] = [];
  const route = (method: string, path: string, handler: Handler, open = false) => {
    const keys: string[] = [];
    const pattern = new RegExp(`^${path.replace(/\{(\w+)\}/g, (_, k: string) => (keys.push(k), "([^/]+)"))}$`);
    routes.push({ method, path, pattern, keys, handler, open });
  };
  const body = <T>(ctx: Ctx) => (ctx.body ?? {}) as T;
  const admin = new AdminMock(store);

  // auth
  route(
    "GET",
    "/auth/github/login",
    ({ res, query }) => {
      // The mock skips GitHub: it signs the visitor in and returns them.
      const to = query.get("redirect_to") ?? "/";
      res.statusCode = 302;
      res.setHeader("set-cookie", `${SESSION}=mock; Path=/; HttpOnly; SameSite=Lax`);
      res.setHeader("location", to.startsWith("/") && !to.startsWith("//") ? to : "/");
      res.end();
    },
    true,
  );
  route("GET", "/auth/providers", () => ({ github: true, oidc: { displayName: "SSO" } }), true);
  route("POST", "/auth/logout", ({ res }) => {
    res.setHeader("set-cookie", `${SESSION}=; Path=/; Max-Age=0`);
    json(res, 204);
  });
  route("GET", "/me", () => store.me);
  route("GET", "/install", () => admin.install());
  // WP-18 c: the platform admin area.
  route("PATCH", "/install", (ctx) => admin.updateInstall(body(ctx)));
  route("GET", "/users", ({ query }) => page(admin.users(), query));
  route("PUT", "/teams/{team}/quota", (ctx) => admin.setQuota(ctx.params.team, body(ctx)));
  route("GET", "/teams/{team}/usage", () => admin.usage());
  route("GET", "/admin/audit", ({ query }) => admin.audit(query));
  route("GET", "/teams", () => ({ items: admin.teams() }));

  // github
  route("GET", "/github/installations", () => ({ items: store.installations, installUrl: "https://github.com/apps/ployd/installations/new" }));
  route("GET", "/github/installations/{installation}/repositories", ({ params, query }) => {
    const q = (query.get("q") ?? "").toLowerCase();
    const repos = (store.repos.get(Number(params.installation)) ?? []).filter((r) => r.name.toLowerCase().includes(q));
    return page(repos, query);
  });

  // projects
  route("GET", "/teams/{team}/projects", ({ params, query }) => {
    const team = store.me.memberships.find((m) => m.team.id === params.team || m.team.slug === params.team);
    if (!team) throw new MockError(404, "not_found", "No such team");
    const items = [...store.projects.values()].filter((p) => p.teamId === team.team.id).sort((a, b) => a.name.localeCompare(b.name));
    return page(items, query);
  });
  route("POST", "/teams/{team}/projects", (ctx) => {
    ctx.res.statusCode = 201;
    return store.createProject(body(ctx));
  });
  route("GET", "/projects/{project}", ({ params }) => store.project(params.project));
  route("PATCH", "/projects/{project}", (ctx) => store.updateProject(ctx.params.project, body(ctx)));
  route("DELETE", "/projects/{project}", ({ params, res }) => {
    store.project(params.project);
    store.projects.delete(params.project);
    json(res, 204);
  });
  route("PUT", "/projects/{project}/auto-deploy", (ctx) => store.setAutoDeploy(ctx.params.project, Boolean(body<{ paused: boolean }>(ctx).paused)));

  // env vars
  route("GET", "/projects/{project}/env-vars", ({ params, query }) => store.listEnvVars(params.project, query.get("scope") ?? undefined));
  route("POST", "/projects/{project}/env-vars", (ctx) => {
    ctx.res.statusCode = 201;
    return store.addEnvVar(ctx.params.project, body(ctx));
  });
  route("POST", "/projects/{project}/env-vars/import", (ctx) => store.importEnvVars(ctx.params.project, body(ctx)));
  route("GET", "/env-vars/{envVar}", ({ params }) => store.envVar(params.envVar));
  route("PATCH", "/env-vars/{envVar}", (ctx) => store.updateEnvVar(ctx.params.envVar, body(ctx)));
  route("DELETE", "/env-vars/{envVar}", ({ params, res }) => {
    store.deleteEnvVar(params.envVar);
    json(res, 204);
  });

  // builds
  route("GET", "/projects/{project}/builds", ({ params, query }) => {
    store.project(params.project);
    const items = [...store.builds.values()]
      .filter((b) => b.projectId === params.project && (!query.get("status") || b.status === query.get("status")) && (!query.get("branch") || b.branch === query.get("branch")))
      .sort((a, b) => b.createdAt.localeCompare(a.createdAt) || b.id.localeCompare(a.id));
    return page(items, query);
  });
  route("POST", "/projects/{project}/builds", (ctx) => {
    const b = body<{ branch?: string; commitSha?: string }>(ctx);
    if (!b.branch) throw new MockError(400, "bad_request", "branch is required");
    ctx.res.statusCode = 201;
    return store.createBuild(ctx.params.project, { branch: b.branch, commitSha: b.commitSha });
  });
  route("GET", "/builds/{build}", ({ params }) => store.build(params.build));
  route("POST", "/builds/{build}/cancel", ({ params }) => store.cancelBuild(params.build));
  route("POST", "/builds/{build}/approve", ({ params }) => store.approveBuild(params.build));
  route("GET", "/builds/{build}/logs", ({ req, res, params }) => {
    const build = store.build(params.build);
    const after = Number(req.headers["last-event-id"] ?? "0") || 0;
    res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache", connection: "keep-alive" });
    res.write(": connected\n\n");
    for (const line of store.logs.get(build.id) ?? []) {
      if (line.seq > after) res.write(`id: ${line.seq}\nevent: log\ndata: ${JSON.stringify(line)}\n\n`);
    }
    const end = (status: string) => {
      res.write(`event: end\ndata: ${JSON.stringify({ status })}\n\n`);
      res.end();
    };
    if (build.status !== "queued" && build.status !== "running") return end(build.status);
    const off = store.subscribe(build.id, (ev) => {
      if (ev.type === "log") res.write(`id: ${ev.line.seq}\nevent: log\ndata: ${JSON.stringify(ev.line)}\n\n`);
      else {
        off();
        end(ev.status);
      }
    });
    req.on("close", off);
  });

  // environments and releases
  route("GET", "/projects/{project}/environments", ({ params, query }) => {
    store.project(params.project);
    const kind = query.get("kind");
    const items = [...store.environments.values()].filter((e) => e.projectId === params.project && (!kind || e.kind === kind));
    items.sort((a, b) => (a.kind === b.kind ? (b.createdAt ?? "").localeCompare(a.createdAt ?? "") : a.kind === "production" ? -1 : 1));
    return page(items, query);
  });
  route("GET", "/environments/{environment}", ({ params }) => store.environment(params.environment));
  route("DELETE", "/environments/{environment}", ({ params, res }) => {
    store.deleteEnvironment(params.environment);
    json(res, 204);
  });
  route("POST", "/environments/{environment}/wake", (ctx) => {
    ctx.res.statusCode = 202;
    return store.wakeEnvironment(ctx.params.environment);
  });
  route("POST", "/environments/{environment}/share-links", (ctx) => {
    ctx.res.statusCode = 201;
    return store.createShareLink(ctx.params.environment, body<{ expiresInSeconds?: number }>(ctx).expiresInSeconds);
  });
  route("POST", "/releases/{release}/promote", (ctx) => {
    ctx.res.statusCode = 201;
    return store.promote(ctx.params.release);
  });
  route("GET", "/environments/{environment}/releases", ({ params, query }) => page(store.listReleases(params.environment), query));
  route("POST", "/environments/{environment}/rollback", (ctx) => {
    const { releaseId } = body<{ releaseId?: string }>(ctx);
    if (!releaseId) throw new MockError(400, "bad_request", "releaseId is required");
    ctx.res.statusCode = 201;
    return store.rollback(ctx.params.environment, releaseId);
  });
  route("GET", "/releases/{release}", ({ params }) => store.getRelease(params.release));
  route("PATCH", "/releases/{release}", (ctx) => store.pin(ctx.params.release, Boolean(body<{ pinned: boolean }>(ctx).pinned)));

  // jobs (HTTP jobs, WP-19a)
  route("GET", "/projects/{project}/jobs", ({ params }) => store.listJobs(params.project));
  route("POST", "/projects/{project}/jobs", (ctx) => {
    const j = store.createJob(ctx.params.project, body(ctx));
    ctx.res.statusCode = 201;
    return j;
  });
  route("GET", "/jobs/{job}", ({ params }) => store.job(params.job));
  route("PATCH", "/jobs/{job}", (ctx) => store.updateJob(ctx.params.job, body(ctx)));
  route("DELETE", "/jobs/{job}", ({ params, res }) => {
    store.deleteJob(params.job);
    json(res, 204);
  });
  route("GET", "/jobs/{job}/runs", ({ params, query }) => {
    store.job(params.job);
    return page(store.listJobRuns(params.job), query);
  });
  route("POST", "/jobs/{job}/runs", (ctx) => {
    const run = store.runJob(ctx.params.job);
    ctx.res.statusCode = 202;
    return run;
  });
  route("GET", "/job-runs/{run}", ({ params }) => store.jobRun(params.run));

  // custom domains (WP-17)
  const domains = new MockDomains(store);
  route("GET", "/projects/{project}/domains", ({ params }) => domains.list(params.project));
  route("POST", "/projects/{project}/domains", (ctx) => {
    const d = domains.create(ctx.params.project, body(ctx));
    ctx.res.statusCode = 201;
    return d;
  });
  route("GET", "/domains/{domain}", ({ params }) => domains.get(params.domain));
  route("DELETE", "/domains/{domain}", ({ params, res }) => {
    domains.delete(params.domain);
    json(res, 204);
  });
  route("POST", "/domains/{domain}/verify", ({ params }) => domains.verify(params.domain));

  // workflows (WP-25)
  const wfs = new MockWorkflows(store);
  route("GET", "/teams/{team}/workflows", ({ params }) => wfs.list(params.team));
  route("POST", "/teams/{team}/workflows", (ctx) => {
    const w = wfs.create(ctx.params.team, body(ctx));
    ctx.res.statusCode = 201;
    return w;
  });
  route("GET", "/workflows/{workflow}", ({ params }) => wfs.get(params.workflow));
  route("PUT", "/workflows/{workflow}", (ctx) => wfs.update(ctx.params.workflow, body(ctx)));
  route("DELETE", "/workflows/{workflow}", ({ params, res }) => {
    wfs.delete(params.workflow);
    json(res, 204);
  });
  route("GET", "/workflows/{workflow}/runs", ({ params, query }) => page(wfs.listRuns(params.workflow), query));
  route("POST", "/workflows/{workflow}/runs", (ctx) => {
    const r = wfs.run(ctx.params.workflow, ctx.body as Record<string, unknown> | undefined);
    ctx.res.statusCode = 202;
    return r;
  });
  route("GET", "/workflow-runs/{workflowRun}", ({ params }) => wfs.getRun(params.workflowRun));

  // external databases (WP-23)
  const dbs = new MockDatabases(store);
  route("GET", "/teams/{team}/db-connections", ({ params }) => dbs.list(params.team));
  route("POST", "/teams/{team}/db-connections", (ctx) => {
    const c = dbs.create(ctx.params.team, body(ctx));
    ctx.res.statusCode = 201;
    return c;
  });
  route("GET", "/db-connections/{dbConnection}", ({ params }) => dbs.get(params.dbConnection));
  route("PATCH", "/db-connections/{dbConnection}", (ctx) => dbs.update(ctx.params.dbConnection, body(ctx)));
  route("DELETE", "/db-connections/{dbConnection}", ({ params, res }) => {
    dbs.delete(params.dbConnection);
    json(res, 204);
  });
  route("POST", "/db-connections/{dbConnection}/test", (ctx) => {
    ctx.res.statusCode = 202;
    return dbs.test(ctx.params.dbConnection);
  });
  route("GET", "/projects/{project}/db-links", ({ params }) => dbs.listLinks(params.project));
  route("POST", "/projects/{project}/db-links", (ctx) => {
    const l = dbs.link(ctx.params.project, body(ctx));
    ctx.res.statusCode = 201;
    return l;
  });
  route("DELETE", "/db-links/{dbLink}", ({ params, res }) => {
    dbs.unlink(params.dbLink);
    json(res, 204);
  });

  async function handle(req: IncomingMessage, res: ServerResponse, next?: () => void): Promise<void> {
    const url = new URL(req.url ?? "/", "http://mock");
    try {
      if (url.pathname === "/__mock/reset" && req.method === "POST") {
        store.reset();
        admin.reset();
        domains.clear();
        dbs.clear();
        wfs.clear();
        return json(res, 204);
      }
      if (url.pathname === "/__mock/permissions" && req.method === "PUT") {
        // Test hook: set the signed-in user's permissions in the first team
        // (null = the owner template).
        const perms = (await readBody(req)) as typeof OWNER_PERMISSIONS | null;
        store.me.memberships[0] = { ...store.me.memberships[0], permissions: perms ?? [...OWNER_PERMISSIONS] };
        return json(res, 204);
      }
      if (!url.pathname.startsWith("/api/v1/")) {
        if (next) return next();
        return json(res, 404, { error: { code: "not_found", message: "Not found" } });
      }
      const path = url.pathname.slice("/api/v1".length);
      let methodMatched = false;
      for (const r of routes) {
        const m = r.pattern.exec(path);
        if (!m) continue;
        methodMatched = true;
        if (r.method !== req.method) continue;
        if (!r.open && !hasSession(req)) throw new MockError(401, "unauthorized", "Sign in first");
        const params = Object.fromEntries(r.keys.map((k, i) => [k, decodeURIComponent(m[i + 1])]));
        const ctx: Ctx = { req, res, params, query: url.searchParams, body: await readBody(req) };
        const out = await r.handler(ctx);
        if (!res.headersSent && !res.writableEnded) json(res, res.statusCode || 200, out);
        return;
      }
      throw methodMatched ? new MockError(405, "bad_request", "Method not allowed") : new MockError(404, "not_found", "Not found");
    } catch (e) {
      if (res.headersSent) return void res.end();
      if (e instanceof MockError) return json(res, e.status, { error: { code: e.code, message: e.message } });
      return json(res, 500, { error: { code: "internal", message: String(e) } });
    }
  }

  /** The operations the mock implements, as (method, OpenAPI path). */
  const operations = routes.map((r) => ({ method: r.method, path: r.path }));
  return Object.assign(handle, { operations });
}
