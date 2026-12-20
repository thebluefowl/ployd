// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// @vitest-environment node
//
// The mock must answer exactly as contracts/openapi.yaml says: every route
// it serves is an operation there, and its responses validate against the
// operation's response schema.
import { readFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";

import Ajv from "ajv";
import { afterAll, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { parse } from "yaml";

import { createMockHandler } from "./server.ts";
import { MockStore } from "./store.ts";

type Spec = { paths: Record<string, Record<string, { responses: Record<string, { content?: Record<string, { schema: object }> }> }>> };
const spec = parse(readFileSync(new URL("../../../contracts/openapi.yaml", import.meta.url), "utf8")) as Spec;
const ajv = new Ajv({ strict: false, validateFormats: false, allErrors: true });
ajv.addSchema(spec as object, "openapi");

const store = new MockStore({ stepMs: 1 });
const handler = createMockHandler(store);
let server: Server;
let base: string;
const cookie = "ployd_session=mock";

beforeAll(async () => {
  server = createServer((req, res) => void handler(req, res));
  await new Promise<void>((r) => server.listen(0, "127.0.0.1", r));
  base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
});
afterAll(() => new Promise<void>((r) => server.close(() => r())));
beforeEach(() => store.reset());

/** Finds the OpenAPI operation for a concrete path. */
function operationFor(method: string, path: string) {
  for (const [tmpl, ops] of Object.entries(spec.paths)) {
    const re = new RegExp(`^${tmpl.replace(/\{\w+\}/g, "[^/]+")}$`);
    if (re.test(path) && ops[method.toLowerCase()]) return { tmpl, op: ops[method.toLowerCase()] };
  }
  return undefined;
}

/** Calls the mock and checks the response against the contract. */
async function api<T = unknown>(method: string, path: string, body?: unknown, auth = true): Promise<{ status: number; data: T }> {
  const res = await fetch(`${base}/api/v1${path}`, {
    method,
    redirect: "manual",
    headers: { ...(auth ? { cookie } : {}), ...(body !== undefined ? { "content-type": "application/json" } : {}) },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  const data = (text ? JSON.parse(text) : undefined) as T;
  const found = operationFor(method, path.split("?")[0]);
  expect(found, `${method} ${path} is not in openapi.yaml`).toBeDefined();
  const declared = found!.op.responses[String(res.status)];
  if (res.status >= 400) {
    // Errors use the shared shape, whatever status.
    const ok = ajv.validate({ $ref: "openapi#/components/schemas/Error" }, data);
    expect(ok, JSON.stringify(ajv.errors)).toBe(true);
  } else {
    expect(declared, `${method} ${found!.tmpl} answered ${res.status}, which the contract does not list`).toBeDefined();
    const schema = declared.content?.["application/json"]?.schema;
    if (schema) {
      const ok = ajv.validate(rewriteRefs(schema) as object, data);
      expect(ok, `${method} ${path}: ${JSON.stringify(ajv.errors)}`).toBe(true);
    }
  }
  return { status: res.status, data };
}

function rewriteRefs(s: unknown): unknown {
  if (Array.isArray(s)) return s.map(rewriteRefs);
  if (s && typeof s === "object") {
    return Object.fromEntries(Object.entries(s).map(([k, v]) => [k, k === "$ref" ? `openapi${v as string}` : rewriteRefs(v)]));
  }
  return s;
}

async function sse(path: string): Promise<{ event: string; id?: string; data: string }[]> {
  const res = await fetch(`${base}/api/v1${path}`, { headers: { cookie } });
  expect(res.headers.get("content-type")).toBe("text/event-stream");
  const text = await res.text();
  return text
    .split("\n\n")
    .filter((b) => b && !b.startsWith(":"))
    .map((b) => {
      const f = Object.fromEntries(b.split("\n").map((l) => [l.slice(0, l.indexOf(":")), l.slice(l.indexOf(":") + 2)]));
      return { event: f.event, id: f.id, data: f.data };
    });
}

const team = "team_01jf3v8k2m4n6p8r0s2t4v6x8z";

describe("mock API", () => {
  it("serves only operations from openapi.yaml", () => {
    for (const { method, path } of handler.operations) {
      expect(spec.paths[path]?.[method.toLowerCase()], `${method} ${path}`).toBeDefined();
    }
  });

  it("needs a session, and sign-in sets one", async () => {
    expect((await api("GET", "/me", undefined, false)).status).toBe(401);
    const res = await fetch(`${base}/api/v1/auth/github/login?redirect_to=/projects`, { redirect: "manual" });
    expect(res.status).toBe(302);
    expect(res.headers.get("location")).toBe("/projects");
    expect(res.headers.get("set-cookie")).toMatch(/^ployd_session=/);
    const evil = await fetch(`${base}/api/v1/auth/github/login?redirect_to=//evil.example`, { redirect: "manual" });
    expect(evil.headers.get("location")).toBe("/");
    expect((await api("GET", "/me")).status).toBe(200);
  });

  it("lists GitHub repos with a search filter and cursor pagination", async () => {
    const { data } = await api<{ items: { name: string }[] }>("GET", "/github/installations/1001/repositories?q=SITE");
    expect(data.items.map((r) => r.name)).toEqual(["marketing-site"]);
    const page1 = await api<{ items: unknown[]; nextCursor?: string }>("GET", "/github/installations/1001/repositories?limit=3");
    expect(page1.data.items).toHaveLength(3);
    const page2 = await api<{ items: unknown[]; nextCursor?: string }>("GET", `/github/installations/1001/repositories?limit=3&cursor=${page1.data.nextCursor}`);
    expect(page2.data.items).toHaveLength(3);
    const last = await api<{ items: unknown[]; nextCursor?: string }>("GET", `/github/installations/1001/repositories?limit=3&cursor=${page2.data.nextCursor}`);
    expect(last.data.nextCursor).toBeUndefined();
  });

  it("creates a project, builds it, streams the log over SSE and goes live", async () => {
    const { status, data: p } = await api<{ id: string; productionUrl: string }>("POST", `/teams/${team}/projects`, {
      name: "Marketing site",
      repo: { owner: "acme", name: "marketing-site", installationId: 1001 },
    });
    expect(status).toBe(201);
    expect(p.productionUrl).toBe("https://marketing-site.apps.example.com");
    const { data: builds } = await api<{ items: { id: string; status: string }[] }>("GET", `/projects/${p.id}/builds`);
    expect(builds.items).toHaveLength(1);
    const events = await sse(`/builds/${builds.items[0].id}/logs`);
    const logs = events.filter((e) => e.event === "log");
    expect(logs.length).toBeGreaterThan(5);
    expect(logs.map((e) => Number(e.id))).toEqual(logs.map((_, i) => i + 1));
    for (const e of logs) expect(ajv.validate({ $ref: "openapi#/components/schemas/LogLine" }, JSON.parse(e.data)), JSON.stringify(ajv.errors)).toBe(true);
    expect(events.at(-1)).toMatchObject({ event: "end", data: JSON.stringify({ status: "succeeded" }) });

    // Resume after a disconnect: only lines after Last-Event-ID.
    const res = await fetch(`${base}/api/v1/builds/${builds.items[0].id}/logs`, { headers: { cookie, "last-event-id": String(logs.length - 2) } });
    expect((await res.text()).match(/event: log/g)).toHaveLength(2);

    const { data: build } = await api<{ status: string; releaseId: string }>("GET", `/builds/${builds.items[0].id}`);
    expect(build.status).toBe("succeeded");
    const { data: envs } = await api<{ items: { kind: string; state: string; currentReleaseId: string }[] }>("GET", `/projects/${p.id}/environments`);
    expect(envs.items[0]).toMatchObject({ kind: "production", state: "running", currentReleaseId: build.releaseId });
  });

  it("rolls back: new rollback release, env values kept, auto-deploy paused", async () => {
    const { data: projects } = await api<{ items: { id: string; autoDeployPaused: boolean }[] }>("GET", `/teams/acme/projects`);
    const p = projects.items[0];
    const { data: envs } = await api<{ items: { id: string; kind: string }[] }>("GET", `/projects/${p.id}/environments`);
    const prod = envs.items.find((e) => e.kind === "production")!;
    const preview = envs.items.find((e) => e.kind === "preview")!;
    const { data: rels } = await api<{ items: { id: string; current: boolean }[] }>("GET", `/environments/${prod.id}/releases`);
    expect(rels.items.map((r) => r.current)).toEqual([true, false]);
    const target = rels.items[1];

    const { data: previewRels } = await api<{ items: { id: string }[] }>("GET", `/environments/${preview.id}/releases`);
    const wrong = await api<{ error: { code: string } }>("POST", `/environments/${prod.id}/rollback`, { releaseId: previewRels.items[0].id });
    expect(wrong.status).toBe(409);
    expect(wrong.data.error.code).toBe("release_not_in_environment");

    const { status, data: r } = await api<{ source: string; rolledBackFrom: string; current: boolean; envChanged: boolean; commitSha: string }>(
      "POST",
      `/environments/${prod.id}/rollback`,
      { releaseId: target.id },
    );
    expect(status).toBe(201);
    expect(r).toMatchObject({ source: "rollback", rolledBackFrom: target.id, current: true });
    // UC1: it runs with today's env values, so its snapshot matches them.
    expect(r.envChanged).toBe(false);
    expect((await api<{ autoDeployPaused: boolean }>("GET", `/projects/${p.id}`)).data.autoDeployPaused).toBe(true);
    expect((await api<{ autoDeployPaused: boolean }>("PUT", `/projects/${p.id}/auto-deploy`, { paused: false })).data.autoDeployPaused).toBe(false);
  });

  it("keeps env var values out of lists and shows only browser values", async () => {
    const p = [...store.projects.values()][0];
    const { status, data: v } = await api<{ id: string; reachesBrowser: boolean; value?: string }>("POST", `/projects/${p.id}/env-vars`, {
      key: "VITE_X",
      value: "secret",
      kind: "build",
      scope: "preview",
    });
    expect(status).toBe(201);
    expect(v.reachesBrowser).toBe(true);
    expect(v.value).toBeUndefined();
    const { data: list } = await api<{ items: { key: string; value?: string }[]; missing: string[] }>("GET", `/projects/${p.id}/env-vars?scope=preview`);
    expect(list.items.map((i) => i.key)).toEqual(["PUBLIC_FEATURE_FLAGS", "VITE_X"]);
    expect(list.items.every((i) => i.value === undefined)).toBe(true);
    expect(list.missing).toEqual(["STRIPE_PUBLISHABLE_KEY"]);
    expect((await api<{ value: string }>("GET", `/env-vars/${v.id}`)).data.value).toBe("secret");
    const { data: runtime } = await api<{ id: string }>("POST", `/projects/${p.id}/env-vars`, { key: "DB_PASSWORD", value: "hunter2", kind: "runtime", scope: "production" });
    expect((await api<{ value?: string }>("GET", `/env-vars/${runtime.id}?reveal=true`)).data.value).toBeUndefined();
    const dup = await api("POST", `/projects/${p.id}/env-vars`, { key: "VITE_X", value: "x", kind: "build", scope: "preview" });
    expect(dup.status).toBe(409);
    const imp = await api<{ created: string[]; skipped: string[] }>("POST", `/projects/${p.id}/env-vars/import`, { dotenv: "# c\nVITE_X=1\nNEW=\"two\"\n", scope: "preview", kind: "runtime", overwrite: false });
    expect(imp.data).toMatchObject({ created: ["NEW"], skipped: ["VITE_X"] });
    expect((await api("DELETE", `/env-vars/${v.id}`)).status).toBe(204);
  });

  it("refuses repos the caller cannot read and duplicate slugs", async () => {
    const r = await api<{ error: { code: string } }>("POST", `/teams/${team}/projects`, { name: "x", repo: { owner: "acme", name: "nope", installationId: 1001 } });
    expect(r.data.error.code).toBe("repo_not_readable");
    const d = await api<{ error: { code: string } }>("POST", `/teams/${team}/projects`, { name: "admin-console", repo: { owner: "acme", name: "admin-console", installationId: 1001 } });
    expect(d.status).toBe(409);
  });
  it("lists, adds, runs and pauses HTTP jobs, and keeps ployd.toml jobs read-only", async () => {
    const { data: projects } = await api<{ items: { id: string }[] }>("GET", `/teams/${team}/projects`);
    const pid = projects.items[0].id;
    const { data: jobs } = await api<{ items: { id: string; name: string; definedInRepo: boolean; lastRun?: { status: string } }[] }>("GET", `/projects/${pid}/jobs`);
    expect(jobs.items.map((j) => j.name)).toEqual(["cleanup", "refresh", "weekly-report"]);
    const refresh = jobs.items.find((j) => j.name === "refresh")!;
    expect(refresh.definedInRepo).toBe(true);
    expect(refresh.lastRun?.status).toBe("skipped_overlap");
    expect((await api("PATCH", `/jobs/${refresh.id}`, { schedule: "* * * * *" })).status).toBe(409);
    expect((await api("DELETE", `/jobs/${refresh.id}`)).status).toBe(409);
    expect((await api<{ enabled: boolean }>("PATCH", `/jobs/${refresh.id}`, { enabled: false })).data.enabled).toBe(false);
    const { status, data: j } = await api<{ id: string }>("POST", `/projects/${pid}/jobs`, { name: "ping", type: "http", path: "/api/ping", schedule: "*/5 * * * *" });
    expect(status).toBe(201);
    expect((await api("POST", `/projects/${pid}/jobs`, { name: "ping", type: "http", path: "/x" })).status).toBe(409);
    expect((await api("POST", `/projects/${pid}/jobs`, { name: "m", type: "command", command: "x" })).status).toBe(501);
    const { status: rs, data: run } = await api<{ id: string; status: string }>("POST", `/jobs/${j.id}/runs`);
    expect(rs).toBe(202);
    expect(run.status).toBe("running");
    expect((await api<{ status: string }>("POST", `/jobs/${j.id}/runs`)).data.status).toBe("skipped_overlap");
    let done: { status: string; httpStatus?: number } = run;
    for (let i = 0; i < 100 && done.status === "running"; i++) {
      await new Promise((r) => setTimeout(r, 10));
      done = (await api<{ status: string; httpStatus: number }>("GET", `/job-runs/${run.id}`)).data;
    }
    expect(done).toMatchObject({ status: "succeeded", httpStatus: 200 });
    const { data: runs } = await api<{ items: unknown[] }>("GET", `/jobs/${j.id}/runs?limit=1`);
    expect(runs.items).toHaveLength(1);
    expect((await api("DELETE", `/jobs/${j.id}`)).status).toBe(204);
  });

  it("serves the platform admin area: install settings, users and team quotas (WP-18)", async () => {
    await fetch(`${base}/__mock/reset`, { method: "POST" });
    const { data: before } = await api<{ teamQuota: { cpu: string }; retention: { jobRunsDays: number } }>("GET", "/install");
    expect(before.teamQuota.cpu).toBe("8");
    const { data: after } = await api<{ teamQuota: { cpu: string; memory: string }; retention: { jobRunsDays: number } }>("PATCH", "/install", {
      teamQuota: { cpu: "4" },
      retention: { jobRunsDays: 7 },
    });
    expect(after.teamQuota).toMatchObject({ cpu: "4", memory: "16Gi" });
    expect(after.retention.jobRunsDays).toBe(7);
    expect((await api("PATCH", "/install", { teamQuota: { cpu: "lots" } })).status).toBe(400);
    const { data: users } = await api<{ items: { platformAdmin: boolean; teams: unknown[] }[] }>("GET", "/users?limit=50");
    expect(users.items.length).toBeGreaterThan(1);
    expect(users.items.every((u) => Array.isArray(u.teams))).toBe(true);
    const { status, data: t } = await api<{ quota: { cpu: string } }>("PUT", `/teams/${team}/quota`, { cpu: "2", pods: 20 });
    expect(status).toBe(200);
    expect(t.quota.cpu).toBe("2");
    const { data: teams } = await api<{ items: { id: string; quota?: { pods: number } }[] }>("GET", "/teams");
    expect(teams.items.find((x) => x.id === team)?.quota?.pods).toBe(20);
    expect((await api("PUT", "/teams/team_nope/quota", { cpu: "2" })).status).toBe(404);
    expect((await api("PUT", `/teams/${team}/quota`, { memory: "16 gigs" })).status).toBe(400);
    await fetch(`${base}/__mock/reset`, { method: "POST" });
  });

  it("adds a custom domain, refuses reserved and taken names, and checks it through to active", async () => {
    const { data: projects } = await api<{ items: { id: string }[] }>("GET", `/teams/${team}/projects`);
    const a = projects.items[0].id;
    const { data: other } = await api<{ id: string }>("POST", `/teams/${team}/projects`, { name: "Marketing site", repo: { owner: "acme", name: "marketing-site", installationId: 1001 } });
    const b = other.id;
    const { status, data: d } = await api<{ id: string; state: string; dns: { ownershipRecord: string } }>("POST", `/projects/${a}/domains`, { hostname: "www.acme.com" });
    expect(status).toBe(201);
    expect(d.dns.ownershipRecord).toBe("_ployd-challenge.www.acme.com");
    expect((await api<{ error: { code: string } }>("POST", `/projects/${b}/domains`, { hostname: "www.acme.com" })).data.error.code).toBe("hostname_taken");
    expect((await api<{ error: { code: string } }>("POST", `/projects/${a}/domains`, { hostname: "api.apps.example.com" })).data.error.code).toBe("hostname_reserved");
    let state = d.state;
    for (let i = 0; i < 4 && state !== "active"; i++) state = (await api<{ state: string }>("POST", `/domains/${d.id}/verify`)).data.state;
    expect(state).toBe("active");
    expect((await api<{ items: unknown[] }>("GET", `/projects/${a}/domains`)).data.items).toHaveLength(1);
    expect((await api("DELETE", `/domains/${d.id}`)).status).toBe(204);
    expect((await api("GET", `/domains/${d.id}`)).status).toBe(404);
  });

  it("keeps a team's database connections without their credentials and links them per scope", async () => {
    const { data: projects } = await api<{ items: { id: string }[] }>("GET", `/teams/${team}/projects`);
    const p = projects.items[0].id;
    const { status, data: c } = await api<{ id: string; host: string; check: { state: string } }>("POST", `/teams/${team}/db-connections`, { name: "main", engine: "postgres", url: "postgres://app:Hunter2@db.example.com:5432/app" });
    expect(status).toBe(201);
    expect(c.host).toBe("db.example.com:5432");
    expect(JSON.stringify(c)).not.toContain("Hunter2");
    expect((await api("POST", `/teams/${team}/db-connections`, { name: "kv", engine: "redis_rest", url: "https://kv.example.io" })).status).toBe(400);
    const { data: kv } = await api<{ id: string }>("POST", `/teams/${team}/db-connections`, { name: "kv", engine: "redis_rest", url: "https://kv.example.io", token: "t0k" });
    expect(JSON.stringify((await api("GET", `/teams/${team}/db-connections`)).data)).not.toMatch(/Hunter2|t0k/);
    expect((await api("POST", `/db-connections/${c.id}/test`)).status).toBe(202);
    const { status: ls, data: link } = await api<{ id: string; envVarName: string }>("POST", `/projects/${p}/db-links`, { dbConnectionId: c.id, scope: "production" });
    expect(ls).toBe(201);
    expect(link.envVarName).toBe("DATABASE_URL");
    const { data: kvLink } = await api<{ tokenEnvVarName: string }>("POST", `/projects/${p}/db-links`, { dbConnectionId: kv.id, scope: "production" });
    expect(kvLink.tokenEnvVarName).toBe("UPSTASH_REDIS_REST_TOKEN");
    expect((await api("POST", `/projects/${p}/db-links`, { dbConnectionId: kv.id, scope: "production", envVarName: "DATABASE_URL" })).status).toBe(409);
    expect((await api<{ items: unknown[] }>("GET", `/projects/${p}/db-links`)).data.items).toHaveLength(2);
    expect((await api("DELETE", `/db-links/${link.id}`)).status).toBe(204);
    expect((await api("DELETE", `/db-connections/${kv.id}`)).status).toBe(204);
    expect((await api<{ items: unknown[] }>("GET", `/projects/${p}/db-links`)).data.items).toHaveLength(0);
  });

  it("keeps workflows, names their secrets only, versions on a change and records manual runs", async () => {
    const body = { name: "Notify", enabled: true, trigger: { type: "webhook", hmacSecret: "S" }, steps: [{ id: "post", type: "slack", input: { url: "{{secrets.S}}", text: "hi" } }], secrets: { S: "hunter2" } };
    expect((await api("POST", `/teams/${team}/workflows`, { ...body, steps: [{ id: "Bad", type: "slack" }] })).status).toBe(400);
    expect((await api("POST", `/teams/${team}/workflows`, { ...body, steps: [{ id: "post", type: "slack", input: { url: "{{secrets.S}}" } }] })).status).toBe(400);
    const { status, data: w } = await api<{ id: string; version: number; secretNames: string[] }>("POST", `/teams/${team}/workflows`, body);
    expect(status).toBe(201);
    expect(w.secretNames).toEqual(["S"]);
    expect(JSON.stringify((await api("GET", `/teams/${team}/workflows`)).data)).not.toContain("hunter2");
    expect((await api<{ version: number }>("PUT", `/workflows/${w.id}`, { ...body, name: "Renamed" })).data.version).toBe(1);
    expect((await api<{ version: number }>("PUT", `/workflows/${w.id}`, { ...body, trigger: { type: "manual" } })).data.version).toBe(2);
    const { status: rs, data: run } = await api<{ id: string }>("POST", `/workflows/${w.id}/runs`, { x: 1 });
    expect(rs).toBe(202);
    expect((await api<{ items: unknown[] }>("GET", `/workflows/${w.id}/runs`)).data.items).toHaveLength(1);
    expect((await api<{ attempts: unknown[] }>("GET", `/workflow-runs/${run.id}`)).data.attempts).toHaveLength(1);
    expect((await api("DELETE", `/workflows/${w.id}`)).status).toBe(204);
  });
});
