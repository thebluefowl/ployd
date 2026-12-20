// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The team's usage this month against its limits (WP-22): bars with a
// warning from 80%, metrics that need Prometheus say so, and the builds
// waiting for a limit with the reason.
import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router";

import { useTeam } from "../App.tsx";
import { api, call, type Build, type Schemas } from "../api.ts";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago, shortSha } from "../format.ts";

type UsageItem = Schemas["UsageItem"];

const num = (n: number) => (Number.isInteger(n) ? String(n) : n.toFixed(1));

export function UsageBar({ item }: { item: UsageItem }) {
  const pct = item.percent ?? 0;
  return (
    <div className="usage-row" data-testid={`usage-${item.key}`}>
      <div className="usage-head">
        <span className="strong">{item.label}</span>
        {item.warning && <span className="badge badge-warn">{pct >= 100 ? "Limit reached" : "80% used"}</span>}
        <span className="spacer" />
        {item.unavailableReason ? (
          <span className="muted">Not available: {item.unavailableReason}</span>
        ) : (
          <span>
            {num(item.used ?? 0)}
            {item.limit !== undefined ? ` of ${num(item.limit)}` : ""} {item.unit}
          </span>
        )}
      </div>
      {item.limit !== undefined && !item.unavailableReason && (
        <div className="usage-bar" role="progressbar" aria-label={item.label} aria-valuenow={Math.min(pct, 100)} aria-valuemin={0} aria-valuemax={100}>
          <div className={`usage-fill${item.warning ? " usage-fill-warn" : ""}`} style={{ width: `${Math.min(pct, 100)}%` }} />
        </div>
      )}
    </div>
  );
}

export function QueuedBuilds({ builds }: { builds: Build[] }) {
  if (builds.length === 0) return <div className="empty">No builds are waiting.</div>;
  return (
    <table className="table">
      <thead>
        <tr>
          <th>Build</th>
          <th>Branch</th>
          <th>Queued</th>
          <th>Why it waits</th>
        </tr>
      </thead>
      <tbody>
        {builds.map((b) => (
          <tr key={b.id}>
            <td>
              <Link to={`/projects/${b.projectId}/builds/${b.id}`}>{shortSha(b.commitSha)}</Link>
            </td>
            <td>{b.branch}</td>
            <td className="muted">{ago(b.createdAt)}</td>
            <td>{b.queueReason ?? "Waiting for a free build slot."}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

export function Usage() {
  const { teamId } = useTeam();
  const usage = useQuery({
    queryKey: ["usage", teamId],
    queryFn: () => call<Schemas["TeamUsage"]>(api.GET("/teams/{team}/usage", { params: { path: { team: teamId } } })),
    enabled: !!teamId,
    refetchInterval: 15_000,
  });
  if (!teamId) return <div className="pad muted">You are not a member of any team.</div>;
  if (usage.isPending) return <Loading />;
  if (!usage.data) return <ErrorNote error={usage.error} />;
  const u = usage.data;
  const warned = u.items.filter((i) => i.warning);
  return (
    <div className="stack">
      <h1>Usage</h1>
      <p className="muted">
        {new Date(u.periodStart).toLocaleDateString()} to {new Date(Date.parse(u.periodEnd) - 1).toLocaleDateString()} (UTC months).
      </p>
      {warned.length > 0 && (
        <div className="note note-warn">
          Close to a limit: {warned.map((i) => i.label).join(", ")}. At the build-minute limit new builds wait in the queue until the next month or a higher limit.
        </div>
      )}
      <section className="card">
        <div className="card-head strong">This month</div>
        <div className="pad">
          {u.items.map((i) => (
            <UsageBar key={i.key} item={i} />
          ))}
        </div>
      </section>
      <section className="card">
        <div className="card-head strong">Queued builds</div>
        <QueuedBuilds builds={u.queuedBuilds} />
      </section>
    </div>
  );
}
