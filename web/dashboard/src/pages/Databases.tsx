// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// External databases (WP-23). The team page registers connections Ployd
// does not host (Postgres, MySQL, MongoDB, Redis, a Redis REST endpoint, or
// any URL) and shows the reachability test Ployd runs from the team's
// namespace; the URL and token are write-only. A project's Databases tab
// links a connection in one scope; its pods get the variable at their
// next deploy.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";

import { api, call, type Schemas } from "../api.ts";
import { useTeam } from "../App.tsx";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { envPermission, useCan } from "../permissions.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

export type DbConnection = Schemas["DbConnection"];
export type DbLink = Schemas["DbLink"];
export type DbEngine = Schemas["DbEngine"];
type TlsMode = Schemas["DbTlsMode"];

export const ENGINES: { value: DbEngine; label: string; placeholder: string }[] = [
  { value: "postgres", label: "PostgreSQL", placeholder: "postgres://user:password@host:5432/db" },
  { value: "mysql", label: "MySQL", placeholder: "mysql://user:password@host:3306/db" },
  { value: "mongodb", label: "MongoDB", placeholder: "mongodb+srv://user:password@cluster.example.net/db" },
  { value: "redis", label: "Redis", placeholder: "rediss://default:password@host:6379" },
  { value: "redis_rest", label: "Redis REST (URL + token)", placeholder: "https://your-db.example.io" },
  { value: "url", label: "Other (URL)", placeholder: "scheme://user:password@host:port/path" },
];

/** The variable a link sets when none is named (matches the API). */
export function defaultEnvVar(engine: DbEngine): string {
  switch (engine) {
    case "mongodb":
      return "MONGODB_URI";
    case "redis":
      return "REDIS_URL";
    case "redis_rest":
      return "UPSTASH_REDIS_REST_URL";
    default:
      return "DATABASE_URL";
  }
}

/** The token variable of a Redis REST link. */
export function tokenEnvVar(name: string): string {
  return name.endsWith("_URL") ? `${name.slice(0, -4)}_TOKEN` : `${name}_TOKEN`;
}

const CHECK: Record<DbConnection["check"]["state"], { label: string; tone: string }> = {
  pending: { label: "Testing…", tone: "info" },
  ok: { label: "Reachable", tone: "ok" },
  failed: { label: "Unreachable", tone: "bad" },
};

export function CheckState({ check }: { check: DbConnection["check"] }) {
  const c = CHECK[check.state];
  return (
    <span className={`pill pill-${c.tone}`} data-check={check.state} title={check.message}>
      {c.label}
    </span>
  );
}

function engineLabel(e: DbEngine): string {
  return ENGINES.find((x) => x.value === e)?.label ?? e;
}

const connsKey = (teamId: string) => ["db-connections", teamId];

function useConnections(teamId: string) {
  return useQuery({
    queryKey: connsKey(teamId),
    queryFn: () => call<{ items: DbConnection[] }>(api.GET("/teams/{team}/db-connections", { params: { path: { team: teamId } } })),
    enabled: teamId !== "",
    // Poll while a test is running.
    refetchInterval: (q) => (q.state.data?.items.some((c) => c.check.state === "pending") ? 3_000 : false),
  });
}

/** The team's connections (route /databases; permissions are the Shell's, team level). */
export function TeamDatabases() {
  const { teamId } = useTeam();
  const can = useCan();
  const qc = useQueryClient();
  const list = useConnections(teamId);
  const [editing, setEditing] = useState<string | undefined>();
  const refresh = () => void qc.invalidateQueries({ queryKey: connsKey(teamId) });
  const test = useMutation({
    mutationFn: (c: DbConnection) => call<DbConnection>(api.POST("/db-connections/{dbConnection}/test", { params: { path: { dbConnection: c.id } } })),
    onSuccess: refresh,
  });
  const del = useMutation({
    mutationFn: (c: DbConnection) => call<unknown>(api.DELETE("/db-connections/{dbConnection}", { params: { path: { dbConnection: c.id } } })),
    onSuccess: refresh,
  });
  const manage = can("secrets:production");
  return (
    <div className="stack">
      <div className="page-head">
        <h1>Databases</h1>
      </div>
      <div className="muted small">
        Connect databases Ployd does not host, once per team, then link them to projects from a project's Databases tab. Credentials are stored encrypted and never shown again. Ployd tests each connection from a pod in the team's namespace, through the same network rules as your apps.
      </div>
      <section className="card" aria-label="Connections">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorNote error={list.error} />
        ) : list.data.items.length === 0 ? (
          <div className="pad muted">No connections yet.</div>
        ) : (
          <table className="table" aria-label="Connections">
            <thead>
              <tr>
                <th>Name</th>
                <th>Engine</th>
                <th>Host</th>
                <th>Reachability</th>
                <th>Links</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.data.items.map((c) => (
                <tr key={c.id} data-connection={c.name}>
                  <td className="strong mono">{c.name}</td>
                  <td>{engineLabel(c.engine)}</td>
                  <td className="mono small" title={c.redactedUrl}>
                    {c.host}
                    {c.database ? `/${c.database}` : ""}
                  </td>
                  <td>
                    <CheckState check={c.check} />
                    {c.check.message && (
                      <div className="small muted">
                        {c.check.message}
                        {c.check.checkedAt ? ` · ${ago(c.check.checkedAt)}` : ""}
                      </div>
                    )}
                  </td>
                  <td>{c.linkCount ?? 0}</td>
                  <td className="row gap">
                    {manage && (
                      <>
                        <button className="btn btn-small" disabled={test.isPending || c.check.state === "pending"} onClick={() => test.mutate(c)}>
                          Test
                        </button>
                        <button className="btn btn-small" onClick={() => setEditing(editing === c.id ? undefined : c.id)}>
                          Edit
                        </button>
                        <button
                          className="btn btn-small btn-danger-ghost"
                          onClick={() => window.confirm(`Delete ${c.name}? Linked projects lose its variable at their next deploy.`) && del.mutate(c)}
                        >
                          Delete
                        </button>
                      </>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <ErrorNote error={test.error ?? del.error} />
      </section>
      {manage && editing && list.data?.items.find((c) => c.id === editing) && (
        <ConnectionForm
          key={editing}
          teamId={teamId}
          existing={list.data.items.find((c) => c.id === editing)}
          onSaved={() => (setEditing(undefined), refresh())}
        />
      )}
      {manage && !editing && <ConnectionForm teamId={teamId} onSaved={refresh} />}
    </div>
  );
}

/** Add a connection, or change one (the URL and token are write-only: empty keeps them). */
export function ConnectionForm({ teamId, existing, onSaved }: { teamId: string; existing?: DbConnection; onSaved: () => void }) {
  const [name, setName] = useState(existing?.name ?? "");
  const [engine, setEngine] = useState<DbEngine>(existing?.engine ?? "postgres");
  const [url, setUrl] = useState("");
  const [token, setToken] = useState("");
  const [tlsMode, setTlsMode] = useState<TlsMode>(existing?.tlsMode ?? "require");
  const save = useMutation({
    mutationFn: () =>
      existing
        ? call<DbConnection>(
            api.PATCH("/db-connections/{dbConnection}", {
              params: { path: { dbConnection: existing.id } },
              body: { name, tlsMode, ...(url ? { url } : {}), ...(token ? { token } : {}) },
            }),
          )
        : call<DbConnection>(
            api.POST("/teams/{team}/db-connections", {
              params: { path: { team: teamId } },
              body: { name, engine, url, tlsMode, ...(engine === "redis_rest" ? { token } : {}) },
            }),
          ),
    onSuccess: () => {
      setUrl("");
      setToken("");
      if (!existing) setName("");
      onSaved();
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    save.mutate();
  };
  const placeholder = ENGINES.find((x) => x.value === engine)?.placeholder;
  return (
    <form className="card pad form" aria-label={existing ? `Edit ${existing.name}` : "Add a connection"} onSubmit={submit}>
      <div className="strong">{existing ? `Edit ${existing.name}` : "Add a connection"}</div>
      <label>
        Name
        <input className="mono" value={name} onChange={(e) => setName(e.target.value)} placeholder="main-postgres" required />
      </label>
      <label>
        Engine
        <select value={engine} disabled={!!existing} onChange={(e) => setEngine(e.target.value as DbEngine)}>
          {ENGINES.map((x) => (
            <option key={x.value} value={x.value}>
              {x.label}
            </option>
          ))}
        </select>
      </label>
      <label>
        Connection URL{existing && <span className="muted small"> (leave empty to keep the saved one)</span>}
        <input className="mono" type="password" autoComplete="off" value={url} onChange={(e) => setUrl(e.target.value)} placeholder={placeholder} required={!existing} />
      </label>
      {engine === "redis_rest" && (
        <label>
          Token{existing && <span className="muted small"> (leave empty to keep the saved one)</span>}
          <input className="mono" type="password" autoComplete="off" value={token} onChange={(e) => setToken(e.target.value)} required={!existing} />
        </label>
      )}
      <label>
        TLS
        <select value={tlsMode} onChange={(e) => setTlsMode(e.target.value as TlsMode)}>
          <option value="require">Required (certificate not checked)</option>
          <option value="verify-full">Required, certificate verified</option>
          <option value="disable">Not required</option>
        </select>
      </label>
      <div className="row gap">
        <button className="btn btn-primary" type="submit" disabled={save.isPending}>
          {existing ? "Save and test" : "Add and test"}
        </button>
      </div>
      <ErrorNote error={save.error} />
    </form>
  );
}

/** A project's links (route /projects/:id/databases). */
export function ProjectDatabases() {
  const p = useProjectContext();
  const can = useCan();
  const qc = useQueryClient();
  const key = ["db-links", p.id];
  const links = useQuery({
    queryKey: key,
    queryFn: () => call<{ items: DbLink[] }>(api.GET("/projects/{project}/db-links", { params: { path: { project: p.id } } })),
  });
  const conns = useConnections(p.teamId);
  const refresh = () => void qc.invalidateQueries({ queryKey: key });
  const del = useMutation({
    mutationFn: (l: DbLink) => call<unknown>(api.DELETE("/db-links/{dbLink}", { params: { path: { dbLink: l.id } } })),
    onSuccess: refresh,
  });
  const anyLink = can("secrets:preview") || can("secrets:production");
  return (
    <div className="stack">
      <div className="muted small">
        A linked database reaches the environments of its scope as a runtime variable at their next deploy. A branch link wins over the preview link for that branch's previews.
      </div>
      <section className="card" aria-label="Linked databases">
        {links.isPending ? (
          <Loading />
        ) : links.error ? (
          <ErrorNote error={links.error} />
        ) : links.data.items.length === 0 ? (
          <div className="pad muted">No databases linked.</div>
        ) : (
          <table className="table" aria-label="Linked databases">
            <thead>
              <tr>
                <th>Variable</th>
                <th>Connection</th>
                <th>Scope</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {links.data.items.map((l) => (
                <tr key={l.id} data-link={`${l.envVarName}@${l.scope}`}>
                  <td className="mono">
                    {l.envVarName}
                    {l.tokenEnvVarName && <div className="small muted">+ {l.tokenEnvVarName}</div>}
                  </td>
                  <td className="mono">{l.dbConnectionName}</td>
                  <td className="mono">{l.scope}</td>
                  <td>
                    {can(envPermission("secrets", l.scope)) && (
                      <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Unlink ${l.envVarName} from ${l.scope}?`) && del.mutate(l)}>
                        Unlink
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <ErrorNote error={del.error} />
      </section>
      {anyLink && <LinkForm projectId={p.id} connections={conns.data?.items ?? []} onSaved={refresh} />}
    </div>
  );
}

export function LinkForm({ projectId, connections, onSaved }: { projectId: string; connections: DbConnection[]; onSaved: () => void }) {
  const can = useCan();
  const [conn, setConn] = useState("");
  const [scope, setScope] = useState(can("secrets:production") ? "production" : "preview");
  const [branch, setBranch] = useState("");
  const [name, setName] = useState("");
  const chosen = connections.find((c) => c.id === conn);
  const effectiveScope = scope === "branch" ? `branch:${branch.trim()}` : scope;
  const varName = name.trim() || (chosen ? defaultEnvVar(chosen.engine) : "");
  const link = useMutation({
    mutationFn: () =>
      call<DbLink>(
        api.POST("/projects/{project}/db-links", {
          params: { path: { project: projectId } },
          body: { dbConnectionId: conn, scope: effectiveScope, ...(name.trim() ? { envVarName: name.trim() } : {}) },
        }),
      ),
    onSuccess: () => {
      setName("");
      onSaved();
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    link.mutate();
  };
  if (connections.length === 0) {
    return <div className="card pad muted small">The team has no database connections yet: add one on the team's Databases page.</div>;
  }
  return (
    <form className="card pad form" aria-label="Link a database" onSubmit={submit}>
      <div className="strong">Link a database</div>
      <label>
        Connection
        <select value={conn} onChange={(e) => setConn(e.target.value)} required>
          <option value="">Choose…</option>
          {connections.map((c) => (
            <option key={c.id} value={c.id}>
              {c.name} ({engineLabel(c.engine)})
            </option>
          ))}
        </select>
      </label>
      <label>
        Scope
        <select value={scope} onChange={(e) => setScope(e.target.value)}>
          {can("secrets:production") && <option value="production">Production</option>}
          {can("secrets:preview") && <option value="preview">Every preview</option>}
          {can("secrets:preview") && <option value="branch">The previews of one branch</option>}
        </select>
      </label>
      {scope === "branch" && (
        <label>
          Branch
          <input className="mono" value={branch} onChange={(e) => setBranch(e.target.value)} placeholder="feature/x" required />
        </label>
      )}
      <label>
        Variable
        <input className="mono" value={name} onChange={(e) => setName(e.target.value)} placeholder={chosen ? defaultEnvVar(chosen.engine) : "DATABASE_URL"} />
      </label>
      {chosen && (
        <div className="small muted" data-testid="link-preview">
          Sets <span className="mono">{varName}</span>
          {chosen.engine === "redis_rest" && (
            <>
              {" "}
              and <span className="mono">{tokenEnvVar(varName)}</span>
            </>
          )}{" "}
          in <span className="mono">{effectiveScope}</span> from the next deploy.
        </div>
      )}
      <div className="row gap">
        <button className="btn btn-primary" type="submit" disabled={link.isPending || !conn}>
          Link
        </button>
      </div>
      <ErrorNote error={link.error} />
    </form>
  );
}
