// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The audit log for platform admins (WP-22): newest first, filtered by team,
// actor, action and time, paged with the API's cursor.
import { useInfiniteQuery } from "@tanstack/react-query";
import { useState } from "react";

import { api, call, type Schemas } from "../../api.ts";
import { ErrorNote, Loading } from "../../components/ui.tsx";

type Entry = Schemas["AuditEntry"];
export interface AuditFilters {
  team: string;
  actor: string;
  action: string;
  from: string;
  to: string;
}
const NONE: AuditFilters = { team: "", actor: "", action: "", from: "", to: "" };

/** Filters to query parameters; empty ones and unparseable dates are left out. */
export function auditQuery(f: AuditFilters): Record<string, string> {
  const q: Record<string, string> = {};
  for (const k of ["team", "actor", "action"] as const) if (f[k].trim()) q[k] = f[k].trim();
  for (const k of ["from", "to"] as const) {
    const t = Date.parse(f[k]);
    if (f[k] && !Number.isNaN(t)) q[k] = new Date(t).toISOString();
  }
  return q;
}

export function AuditTable({ items }: { items: Entry[] }) {
  if (items.length === 0) return <div className="empty">No entries match.</div>;
  return (
    <table className="table">
      <thead>
        <tr>
          <th>When</th>
          <th>Actor</th>
          <th>Action</th>
          <th>Team</th>
          <th>Target</th>
          <th>Details</th>
        </tr>
      </thead>
      <tbody>
        {items.map((e) => (
          <tr key={e.id}>
            <td className="muted" title={e.at}>
              {new Date(e.at).toLocaleString()}
            </td>
            <td>
              {e.actorType}
              {e.actorId && <span className="muted"> {e.actorId}</span>}
            </td>
            <td>{e.action}</td>
            <td className="muted">{e.teamId ?? ""}</td>
            <td className="muted">{[e.targetType, e.targetId].filter(Boolean).join(" ")}</td>
            <td className="muted">
              <code>{Object.keys(e.details).length ? JSON.stringify(e.details) : ""}</code>
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

export function AdminAudit() {
  const [form, setForm] = useState<AuditFilters>(NONE);
  const [applied, setApplied] = useState<AuditFilters>(NONE);
  const log = useInfiniteQuery({
    queryKey: ["admin-audit", applied],
    initialPageParam: "",
    queryFn: ({ pageParam }) =>
      call<Schemas["AuditLog"]>(api.GET("/admin/audit", { params: { query: { ...auditQuery(applied), limit: 50, ...(pageParam ? { cursor: pageParam } : {}) } } })),
    getNextPageParam: (p) => p.nextCursor,
  });
  const field = (k: keyof AuditFilters, label: string, type = "text") => (
    <label>
      {label}
      <input type={type} value={form[k]} onChange={(e) => setForm({ ...form, [k]: e.target.value })} />
    </label>
  );
  return (
    <section className="card">
      <div className="card-head strong">Audit log</div>
      <form
        className="row pad"
        onSubmit={(e) => {
          e.preventDefault();
          setApplied(form);
        }}
      >
        {field("team", "Team ID")}
        {field("actor", "Actor ID")}
        {field("action", "Action")}
        {field("from", "From", "datetime-local")}
        {field("to", "To", "datetime-local")}
        <button className="btn" type="submit">
          Filter
        </button>
      </form>
      {log.isPending ? <Loading /> : log.error ? <ErrorNote error={log.error} /> : <AuditTable items={log.data.pages.flatMap((p) => p.items)} />}
      {log.hasNextPage && (
        <div className="pad">
          <button className="btn" disabled={log.isFetchingNextPage} onClick={() => void log.fetchNextPage()}>
            Load more
          </button>
        </div>
      )}
    </section>
  );
}
