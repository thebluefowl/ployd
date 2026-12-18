// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// External databases (WP-23) for the mock API: a team's connections (never
// returning a URL with its password, or a token) and their links to
// projects per scope. A test the mock runs is decided at once: a host
// ending in ".invalid" fails, anything else passes.
import type { Schemas } from "@ployd/api-client";

import { MockError, type MockStore, newId } from "./store.ts";

type Conn = Schemas["DbConnection"];
type Link = Schemas["DbLink"];
type Engine = Schemas["DbEngine"];

const ENGINES: Engine[] = ["postgres", "mysql", "mongodb", "redis", "redis_rest", "url"];
const NAME = /^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$/;
const VAR = /^[A-Za-z_][A-Za-z0-9_]*$/;

export function defaultVar(engine: Engine): string {
  return { mongodb: "MONGODB_URI", redis: "REDIS_URL", redis_rest: "UPSTASH_REDIS_REST_URL" }[engine as string] ?? "DATABASE_URL";
}

export function tokenVar(name: string): string {
  return name.endsWith("_URL") ? `${name.slice(0, -4)}_TOKEN` : `${name}_TOKEN`;
}

export class MockDatabases {
  readonly conns = new Map<string, Conn>();
  readonly links = new Map<string, Link>();
  private readonly store: MockStore;

  constructor(store: MockStore) {
    this.store = store;
  }

  clear(): void {
    this.conns.clear();
    this.links.clear();
  }

  private describe(raw: string): Pick<Conn, "host" | "database" | "username" | "redactedUrl"> {
    let u: URL;
    try {
      u = new URL(raw);
    } catch {
      throw new MockError(400, "bad_request", "the URL cannot be parsed");
    }
    if (!u.host) throw new MockError(400, "bad_request", "the URL has no host");
    const database = u.pathname.replace(/^\//, "") || undefined;
    const username = decodeURIComponent(u.username) || undefined;
    return { host: u.host, database, username, redactedUrl: `${u.protocol}//${username ? `${username}@` : ""}${u.host}${u.pathname}` };
  }

  private checked(c: Conn): Conn {
    const failed = c.host.split(":")[0].endsWith(".invalid");
    return { ...c, check: { state: failed ? "failed" : "ok", checkedAt: new Date().toISOString(), message: failed ? `${c.host}: the host name does not resolve` : `${c.host} reachable${c.tlsMode === "disable" ? "" : ", TLS offered"}` } };
  }

  list(teamId: string): { items: Conn[] } {
    return { items: [...this.conns.values()].filter((c) => c.teamId === teamId).map((c) => this.withCount(c)) };
  }

  private withCount(c: Conn): Conn {
    return { ...c, linkCount: [...this.links.values()].filter((l) => l.dbConnectionId === c.id).length };
  }

  get(id: string): Conn {
    const c = this.conns.get(id);
    if (!c) throw new MockError(404, "not_found", "No such connection");
    return this.withCount(c);
  }

  create(teamId: string, b: { name?: string; engine?: Engine; url?: string; token?: string; tlsMode?: Conn["tlsMode"] }): Conn {
    if (!NAME.test(b.name ?? "")) throw new MockError(400, "bad_request", "name: lowercase letters, digits and -");
    if (!b.engine || !ENGINES.includes(b.engine)) throw new MockError(400, "bad_request", "unknown engine");
    if (b.engine === "redis_rest" && !b.token) throw new MockError(400, "bad_request", "a redis_rest connection needs its token");
    if ([...this.conns.values()].some((c) => c.teamId === teamId && c.name === b.name)) throw new MockError(409, "conflict", `the team already has a connection named ${b.name}`);
    const now = new Date().toISOString();
    const c: Conn = {
      id: newId("dbc"),
      teamId,
      name: b.name as string,
      engine: b.engine,
      tlsMode: b.tlsMode ?? "require",
      ...this.describe(b.url ?? ""),
      hasToken: b.engine === "redis_rest",
      check: { state: "pending" },
      createdAt: now,
      updatedAt: now,
    };
    const done = this.checked(c);
    this.conns.set(c.id, done);
    return this.withCount(done);
  }

  update(id: string, b: { name?: string; url?: string; token?: string; tlsMode?: Conn["tlsMode"] }): Conn {
    const c = this.get(id);
    if (b.name !== undefined && !NAME.test(b.name)) throw new MockError(400, "bad_request", "name: lowercase letters, digits and -");
    const next: Conn = { ...c, name: b.name ?? c.name, tlsMode: b.tlsMode ?? c.tlsMode, ...(b.url ? this.describe(b.url) : {}), updatedAt: new Date().toISOString() };
    const out = b.url || b.token || b.tlsMode ? this.checked(next) : next;
    this.conns.set(id, out);
    return this.withCount(out);
  }

  test(id: string): Conn {
    const c = this.checked(this.get(id));
    this.conns.set(id, c);
    return this.withCount(c);
  }

  delete(id: string): void {
    this.get(id);
    this.conns.delete(id);
    for (const [k, l] of this.links) if (l.dbConnectionId === id) this.links.delete(k);
  }

  listLinks(projectId: string): { items: Link[] } {
    this.store.project(projectId);
    return { items: [...this.links.values()].filter((l) => l.projectId === projectId) };
  }

  link(projectId: string, b: { dbConnectionId?: string; scope?: string; envVarName?: string }): Link {
    const p = this.store.project(projectId);
    const c = this.conns.get(b.dbConnectionId ?? "");
    if (!c || c.teamId !== p.teamId) throw new MockError(404, "not_found", "no such connection in this project's team");
    const scope = b.scope ?? "";
    if (!/^(production|preview|branch:.+)$/.test(scope)) throw new MockError(400, "bad_request", "scope must be production, preview or branch:<name>");
    const name = b.envVarName || defaultVar(c.engine);
    if (!VAR.test(name) || name.toUpperCase().startsWith("PLOYD_")) throw new MockError(400, "bad_request", `invalid envVarName ${name}`);
    const sets = c.engine === "redis_rest" ? [name, tokenVar(name)] : [name];
    for (const l of this.links.values()) {
      if (l.projectId !== projectId || l.scope !== scope) continue;
      const theirs = l.tokenEnvVarName ? [l.envVarName, l.tokenEnvVarName] : [l.envVarName];
      const clash = theirs.find((n) => sets.includes(n));
      if (clash) throw new MockError(409, "conflict", `${clash} is already set in ${scope} by the link to ${l.dbConnectionName}`);
    }
    const l: Link = {
      id: newId("dbl"),
      projectId,
      dbConnectionId: c.id,
      dbConnectionName: c.name,
      engine: c.engine,
      envVarName: name,
      ...(c.engine === "redis_rest" ? { tokenEnvVarName: tokenVar(name) } : {}),
      scope,
      createdAt: new Date().toISOString(),
    };
    this.links.set(l.id, l);
    return l;
  }

  unlink(id: string): void {
    if (!this.links.delete(id)) throw new MockError(404, "not_found", "No such link");
  }
}
