// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { Link, useParams } from "react-router";

import { api, type Build, call } from "../api.ts";
import { ErrorNote, Loading, StatusPill } from "../components/ui.tsx";
import { ago, duration, shortSha } from "../format.ts";
import { isActive, useEnvironments, useRelease } from "../hooks.ts";
import { useBuildLog } from "../logStream.ts";
import { envPermission, useCan } from "../permissions.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

export function BuildLog() {
  const p = useProjectContext();
  const { buildId = "" } = useParams();
  const qc = useQueryClient();
  const can = useCan();
  const log = useBuildLog(buildId);
  const build = useQuery({
    queryKey: ["build", buildId],
    queryFn: () => call<Build>(api.GET("/builds/{build}", { params: { path: { build: buildId } } })),
    refetchInterval: (q) => (q.state.data && isActive(q.state.data) && !log.ended ? 2000 : false),
  });
  useEffect(() => {
    if (log.ended) void qc.invalidateQueries();
  }, [log.ended, qc]);
  const release = useRelease(build.data?.releaseId);
  const envs = useEnvironments(p.id);
  const env = envs.data?.items.find((e) => e.id === release.data?.environmentId);
  const cancel = useMutation({
    mutationFn: () => call<Build>(api.POST("/builds/{build}/cancel", { params: { path: { build: buildId } } })),
    onSuccess: (b) => qc.setQueryData(["build", buildId], b),
  });

  const bottom = useRef<HTMLDivElement>(null);
  useEffect(() => {
    bottom.current?.scrollIntoView?.({ block: "nearest" });
  }, [log.lines.length]);

  if (build.isPending) return <Loading />;
  if (build.error) return <ErrorNote error={build.error} />;
  const b = build.data;
  const status = log.ended ?? b.status;
  return (
    <div className="stack">
      <div className="row gap">
        <Link to={`/projects/${p.id}`} className="small">
          ← Deployments
        </Link>
      </div>
      <section className="card" aria-label="Build">
        <div className="card-head">
          <h2>
            Build <span className="mono">{shortSha(b.commitSha)}</span>
          </h2>
          <StatusPill status={status} />
          <span className="muted small">
            {b.branch}
            {b.pullRequest ? ` #${b.pullRequest}` : ""} · {b.trigger.replace(/_/g, " ")} · {ago(b.createdAt)}
            {b.finishedAt && ` · ${duration(b.startedAt ?? b.createdAt, b.finishedAt)}`}
          </span>
          <span className="spacer" />
          {isActive(b) && !log.ended && can(envPermission("deploy", b.branch === p.productionBranch ? "production" : "preview")) && (
            <button className="btn btn-small" onClick={() => cancel.mutate()} disabled={cancel.isPending}>
              Cancel build
            </button>
          )}
        </div>
        {b.commitMessage && <div className="pad small">{b.commitMessage}</div>}
        {status === "succeeded" && env && (
          <div className="note note-ok pad" role="status">
            Deployed. Live at{" "}
            <a href={env.url} target="_blank" rel="noreferrer" data-testid="live-url">
              {env.url}
            </a>
            {release.data?.url && (
              <>
                {" "}
                · this release:{" "}
                <a href={release.data.url} target="_blank" rel="noreferrer" className="mono">
                  {release.data.url.replace(/^https:\/\//, "")}
                </a>
              </>
            )}
          </div>
        )}
        {status === "queued" && b.queueReason && <div className="note note-warn pad">Waiting: {b.queueReason}</div>}
        {status === "failed" && b.failureReason && <div className="note note-bad pad">{b.failureReason}</div>}
        <ErrorNote error={cancel.error} />
      </section>
      <section className="log" aria-label="Build log" data-testid="build-log">
        {log.lines.length === 0 && !log.ended && <div className="log-line muted">Waiting for output…</div>}
        {log.hidden > 0 && <div className="log-line muted">{log.hidden} earlier lines hidden.</div>}
        {log.lines.map((l) => (
          <div key={l.seq} className={`log-line log-${l.stream}`}>
            <span className="log-step">{l.step ?? ""}</span>
            <span className="log-text">{l.text}</span>
          </div>
        ))}
        {log.ended && <div className="log-line log-system">Build {log.ended}.</div>}
        {log.error && <div className="log-line log-stderr">{log.error}</div>}
        <div ref={bottom} />
      </section>
    </div>
  );
}
