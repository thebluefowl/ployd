// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { Link, useNavigate } from "react-router";

import { api, type Build, call, type Environment, type Project, type Release } from "../api.ts";
import { Dialog, ErrorNote, Loading, StatusPill } from "../components/ui.tsx";
import { ago, duration, shortId, shortSha } from "../format.ts";
import { isActive, useBuilds, useEnvironments, useReleases } from "../hooks.ts";
import { useCan } from "../permissions.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

export function Deployments() {
  const p = useProjectContext();
  const qc = useQueryClient();
  const nav = useNavigate();
  const can = useCan();
  const builds = useBuilds(p.id);
  const active = builds.data?.items.some(isActive) ?? false;
  const envs = useEnvironments(p.id, active);
  const prod = envs.data?.items.find((e) => e.kind === "production");
  const previews = envs.data?.items.filter((e) => e.kind === "preview") ?? [];
  const releases = useReleases(prod?.id);
  const [rollbackTo, setRollbackTo] = useState<Release | undefined>();

  // When the last running build stops, the release list, environments and project change.
  const wasActive = useRef(active);
  useEffect(() => {
    if (wasActive.current && !active) void qc.invalidateQueries();
    wasActive.current = active;
  }, [active, qc]);

  const deploy = useMutation({
    mutationFn: () => call<Build>(api.POST("/projects/{project}/builds", { params: { path: { project: p.id } }, body: { branch: p.productionBranch } })),
    onSuccess: (b) => {
      void qc.invalidateQueries({ queryKey: ["builds", p.id] });
      void nav(`/projects/${p.id}/builds/${b.id}`);
    },
  });
  const resume = useMutation({
    mutationFn: () => call<Project>(api.PUT("/projects/{project}/auto-deploy", { params: { path: { project: p.id } }, body: { paused: false } })),
    onSuccess: (np) => qc.setQueryData(["project", p.id], np),
  });

  const current = releases.data?.items.find((r) => r.current);
  const canDeploy = can("deploy", "production");

  return (
    <div className="stack">
      {p.autoDeployPaused && (
        <div className="note note-warn row" role="status" aria-label="Auto-deploy paused">
          <div className="grow">
            <strong>Auto-deploy is paused.</strong> Production was rolled back, so pushes to <span className="mono">{p.productionBranch}</span> are built but not deployed until
            you resume.
          </div>
          {canDeploy && (
            <button className="btn" onClick={() => resume.mutate()} disabled={resume.isPending}>
              Resume auto-deploy
            </button>
          )}
        </div>
      )}
      <ErrorNote error={resume.error ?? deploy.error} />

      <section className="card" aria-label="Production">
        <div className="card-head">
          <h2>Production</h2>
          {prod && <StatusPill status={prod.state} />}
          <span className="spacer" />
          {canDeploy && (
            <button className="btn btn-primary" onClick={() => deploy.mutate()} disabled={deploy.isPending}>
              Deploy {p.productionBranch}
            </button>
          )}
        </div>
        {!prod ? (
          <Loading />
        ) : (
          <dl className="facts pad">
            <dt>URL</dt>
            <dd>
              {prod.currentReleaseId ? (
                <a href={prod.url} target="_blank" rel="noreferrer" data-testid="live-url">
                  {prod.url}
                </a>
              ) : (
                <span className="muted">Not live yet: the first build is running.</span>
              )}
            </dd>
            <dt>Current release</dt>
            <dd data-testid="current-release">
              {current ? (
                <>
                  <span className="mono">{shortId(current.id)}</span> · <span className="mono">{shortSha(current.commitSha)}</span> · {sourceText(current, releases.data?.items)} ·{" "}
                  {ago(current.createdAt)}
                </>
              ) : (
                "—"
              )}
            </dd>
          </dl>
        )}
      </section>

      <section className="card" aria-label="Production deployments">
        <div className="card-head">
          <h2>Deployments</h2>
          <span className="muted small">production, newest first</span>
        </div>
        {releases.isPending ? (
          prod ? <Loading /> : null
        ) : releases.error ? (
          <ErrorNote error={releases.error} />
        ) : releases.data.items.length === 0 ? (
          <div className="pad muted">No deployments yet.</div>
        ) : (
          <table className="table" aria-label="Releases">
            <thead>
              <tr>
                <th>Release</th>
                <th>Commit</th>
                <th>Source</th>
                <th>Created</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {releases.data.items.map((r) => (
                <tr key={r.id} data-release={r.id} className={r.current ? "current" : ""}>
                  <td>
                    <span className="mono">{shortId(r.id)}</span>
                    {r.current && <span className="badge badge-ok">current</span>}
                    {r.pinned && <span className="badge">pinned</span>}
                  </td>
                  <td className="mono">{shortSha(r.commitSha)}</td>
                  <td>{sourceText(r, releases.data.items)}</td>
                  <td className="muted">{ago(r.createdAt)}</td>
                  <td className="actions">
                    {r.url && (
                      <a href={r.url} target="_blank" rel="noreferrer" className="small">
                        Visit
                      </a>
                    )}
                    {!r.current && can("rollback", "production") && (
                      <button className="btn btn-small" onClick={() => setRollbackTo(r)}>
                        Roll back to this
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>

      <section className="card" aria-label="Builds">
        <div className="card-head">
          <h2>Builds</h2>
        </div>
        {builds.isPending ? <Loading /> : builds.error ? <ErrorNote error={builds.error} /> : <BuildTable builds={builds.data.items} projectId={p.id} />}
      </section>

      <section className="card" aria-label="Previews">
        <div className="card-head">
          <h2>Previews</h2>
          <span className="muted small">{p.protection.previews ? "team sign-in required" : "public"}</span>
        </div>
        <PreviewTable previews={previews} />
      </section>

      {rollbackTo && prod && <RollbackDialog project={p} env={prod} target={rollbackTo} onClose={() => setRollbackTo(undefined)} />}
    </div>
  );
}

function sourceText(r: Release, all: Release[] = []): string {
  if (r.source === "rollback") {
    const from = all.find((x) => x.id === r.rolledBackFrom);
    return `rollback to ${shortId(from?.id ?? r.rolledBackFrom)}`;
  }
  return r.source;
}

function BuildTable({ builds, projectId }: { builds: Build[]; projectId: string }) {
  if (builds.length === 0) return <div className="pad muted">No builds yet.</div>;
  return (
    <table className="table" aria-label="Build list">
      <thead>
        <tr>
          <th>Status</th>
          <th>Branch</th>
          <th>Commit</th>
          <th>Trigger</th>
          <th>Duration</th>
          <th>Started</th>
        </tr>
      </thead>
      <tbody>
        {builds.map((b) => (
          <tr key={b.id}>
            <td>
              <Link to={`/projects/${projectId}/builds/${b.id}`} aria-label={`Build ${shortId(b.id)}`}>
                <StatusPill status={b.status} />
              </Link>
            </td>
            <td className="mono">
              {b.branch}
              {b.pullRequest ? ` #${b.pullRequest}` : ""}
            </td>
            <td>
              <span className="mono">{shortSha(b.commitSha)}</span> <span className="muted">{b.commitMessage}</span>
            </td>
            <td>{b.trigger.replace(/_/g, " ")}</td>
            <td className="muted">{duration(b.startedAt ?? b.createdAt, b.finishedAt)}</td>
            <td className="muted">{ago(b.createdAt)}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function PreviewTable({ previews }: { previews: Environment[] }) {
  if (previews.length === 0) return <div className="pad muted">No previews. Open a pull request to get one.</div>;
  return (
    <table className="table" aria-label="Preview list">
      <thead>
        <tr>
          <th>Hostname</th>
          <th>Branch</th>
          <th>State</th>
          <th>Last request</th>
        </tr>
      </thead>
      <tbody>
        {previews.map((e) => (
          <tr key={e.id}>
            <td>
              <a href={e.url} target="_blank" rel="noreferrer" className="mono">
                {e.hostname}
              </a>
            </td>
            <td className="mono">
              {e.ref.branch}
              {e.ref.pullRequest ? ` (PR #${e.ref.pullRequest})` : ""}
            </td>
            <td>
              <StatusPill status={e.state} />
            </td>
            <td className="muted">{e.lastRequestAt ? ago(e.lastRequestAt) : "—"}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

export function RollbackDialog({ project, env, target, onClose }: { project: Project; env: Environment; target: Release; onClose: () => void }) {
  const qc = useQueryClient();
  const rollback = useMutation({
    mutationFn: () => call<Release>(api.POST("/environments/{environment}/rollback", { params: { path: { environment: env.id } }, body: { releaseId: target.id } })),
    onSuccess: async () => {
      await qc.invalidateQueries();
      onClose();
    },
  });
  const production = env.kind === "production";
  return (
    <Dialog title={`Roll back ${production ? "production" : env.hostname}`} onClose={onClose}>
      <p>
        Point <span className="mono">{env.hostname}</span> at release <span className="mono">{shortId(target.id)}</span> (commit{" "}
        <span className="mono">{shortSha(target.commitSha)}</span>). Nothing is rebuilt: its files and resolved ployd.toml config, routing included, are reused.
      </p>
      <ul className="bullets">
        <li>
          <strong>Environment variables keep their current values.</strong> They are not restored to what this release was built with.
          {target.envChanged && <span className="warn-text"> Values have changed since this release, so it will run with today's values.</span>}
        </li>
        {production && (
          <li>
            <strong>Auto-deploy will be paused.</strong> Pushes to <span className="mono">{project.productionBranch}</span> will not deploy until someone chooses Resume auto-deploy.
          </li>
        )}
      </ul>
      <ErrorNote error={rollback.error} />
      <div className="row gap end">
        <button className="btn" onClick={onClose}>
          Cancel
        </button>
        <button className="btn btn-danger" onClick={() => rollback.mutate()} disabled={rollback.isPending}>
          {rollback.isPending ? "Rolling back…" : "Roll back"}
        </button>
      </div>
    </Dialog>
  );
}
