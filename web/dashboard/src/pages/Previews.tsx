// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
// WP-12: the previews list (state, wake, share link, promote, delete) and
// the approval of a fork pull request's build.
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useNavigate } from "react-router";

import { api, type Build, call, type Environment, type Project, type Release } from "../api.ts";
import { Dialog, ErrorNote, StatusPill } from "../components/ui.tsx";
import { ago, shortId } from "../format.ts";
import { useCan } from "../permissions.tsx";

interface ShareLink {
  id: string;
  url: string;
  expiresAt: string;
}

export function PreviewTable({ project, previews }: { project: Project; previews: Environment[] }) {
  const can = useCan();
  const [share, setShare] = useState<Environment | undefined>();
  const [promote, setPromote] = useState<Environment | undefined>();
  const [remove, setRemove] = useState<Environment | undefined>();
  const live = previews.filter((e) => e.state !== "deleted");
  if (live.length === 0) {
    const how = project.preview.mode === "none" ? "Previews are off for this project (Settings)." : project.preview.mode === "branch" ? `Push to ${project.preview.branch ?? "the preview branch"} to get one.` : "Open a pull request to get one.";
    return <div className="pad muted">No previews. {how}</div>;
  }
  return (
    <>
      <table className="table" aria-label="Preview list">
        <thead>
          <tr>
            <th>Hostname</th>
            <th>Branch</th>
            <th>State</th>
            <th>Last request</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {live.map((e) => (
            <tr key={e.id} data-environment={e.id}>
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
                {e.countsTowardCap && <span className="badge" title="A running server-app preview counts toward the install's preview cap">counts toward cap</span>}
              </td>
              <td className="muted">{e.lastRequestAt ? ago(e.lastRequestAt) : "—"}</td>
              <td className="actions">
                {(e.state === "sleeping" || e.state === "queued") && <WakeButton env={e} />}
                {project.protection.previews && can("deploy:preview") && (
                  <button className="btn btn-small" onClick={() => setShare(e)}>
                    Share link
                  </button>
                )}
                {e.currentReleaseId && can("promote") && (
                  <button className="btn btn-small" onClick={() => setPromote(e)}>
                    Promote to production
                  </button>
                )}
                {can("deploy:preview") && (
                  <button className="btn btn-small btn-danger" onClick={() => setRemove(e)}>
                    Delete
                  </button>
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {share && <ShareDialog env={share} onClose={() => setShare(undefined)} />}
      {promote && <PromoteDialog project={project} env={promote} onClose={() => setPromote(undefined)} />}
      {remove && <DeleteDialog env={remove} onClose={() => setRemove(undefined)} />}
    </>
  );
}

function WakeButton({ env }: { env: Environment }) {
  const qc = useQueryClient();
  const wake = useMutation({
    mutationFn: () => call<Environment>(api.POST("/environments/{environment}/wake", { params: { path: { environment: env.id } } })),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["environments", env.projectId] }),
  });
  return (
    <>
      <button className="btn btn-small" onClick={() => wake.mutate()} disabled={wake.isPending}>
        Wake
      </button>
      {wake.data?.state === "queued" && <span className="small muted">queued: the preview cap is full</span>}
      {wake.error && <span className="small warn-text">{String(wake.error.message)}</span>}
    </>
  );
}

const SHARE_TTLS: { seconds: number; label: string }[] = [
  { seconds: 3600, label: "1 hour" },
  { seconds: 86400, label: "1 day" },
  { seconds: 604800, label: "7 days" },
  { seconds: 2592000, label: "30 days" },
];

function ShareDialog({ env, onClose }: { env: Environment; onClose: () => void }) {
  const [ttl, setTtl] = useState(604800);
  const create = useMutation({
    mutationFn: () => call<ShareLink>(api.POST("/environments/{environment}/share-links", { params: { path: { environment: env.id } }, body: { expiresInSeconds: ttl } })),
  });
  return (
    <Dialog title={`Share ${env.hostname}`} onClose={onClose}>
      <p>Anyone with the link can open this preview without signing in until it expires. It cannot be revoked early.</p>
      {create.data ? (
        <div className="stack">
          <input className="mono" readOnly value={create.data.url} aria-label="Share link" onFocus={(e) => e.target.select()} />
          <span className="small muted">Expires {new Date(create.data.expiresAt).toLocaleString()}</span>
        </div>
      ) : (
        <label className="row gap">
          Expires after
          <select value={ttl} onChange={(e) => setTtl(Number(e.target.value))} aria-label="Expires after">
            {SHARE_TTLS.map((t) => (
              <option key={t.seconds} value={t.seconds}>
                {t.label}
              </option>
            ))}
          </select>
        </label>
      )}
      <ErrorNote error={create.error} />
      <div className="row gap end">
        <button className="btn" onClick={onClose}>
          Close
        </button>
        {!create.data && (
          <button className="btn btn-primary" onClick={() => create.mutate()} disabled={create.isPending}>
            Create link
          </button>
        )}
      </div>
    </Dialog>
  );
}

function PromoteDialog({ project, env, onClose }: { project: Project; env: Environment; onClose: () => void }) {
  const qc = useQueryClient();
  const nav = useNavigate();
  const promote = useMutation({
    mutationFn: async () => {
      const { data, error, response } = await api.POST("/releases/{release}/promote", { params: { path: { release: env.currentReleaseId ?? "" } } });
      if (!response.ok) await call(Promise.resolve({ data, error, response }));
      return { status: response.status, body: data as Release | Build };
    },
    onSuccess: async (r) => {
      await qc.invalidateQueries();
      onClose();
      // 202: the same commit is rebuilt with production values.
      if (r.status === 202) void nav(`/projects/${project.id}/builds/${r.body.id}`);
    },
  });
  return (
    <Dialog title={`Promote ${env.hostname}`} onClose={onClose}>
      <p>
        Release <span className="mono">{shortId(env.currentReleaseId)}</span> goes to production with production's environment variables. Its image or files are reused, unless a
        build-time variable differs between the preview and production (or the preview came from a fork): then the same commit is rebuilt first.
      </p>
      <ErrorNote error={promote.error} />
      <div className="row gap end">
        <button className="btn" onClick={onClose}>
          Cancel
        </button>
        <button className="btn btn-primary" onClick={() => promote.mutate()} disabled={promote.isPending}>
          {promote.isPending ? "Promoting…" : "Promote"}
        </button>
      </div>
    </Dialog>
  );
}

function DeleteDialog({ env, onClose }: { env: Environment; onClose: () => void }) {
  const qc = useQueryClient();
  const del = useMutation({
    mutationFn: async () => {
      const { error, response } = await api.DELETE("/environments/{environment}", { params: { path: { environment: env.id } } });
      if (!response.ok) await call(Promise.resolve({ error, response }));
    },
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["environments", env.projectId] });
      onClose();
    },
  });
  return (
    <Dialog title={`Delete ${env.hostname}`} onClose={onClose}>
      <p>The preview stops and its hostname stops answering. A new push to the pull request brings it back.</p>
      <ErrorNote error={del.error} />
      <div className="row gap end">
        <button className="btn" onClick={onClose}>
          Cancel
        </button>
        <button className="btn btn-danger" onClick={() => del.mutate()} disabled={del.isPending}>
          Delete preview
        </button>
      </div>
    </Dialog>
  );
}

/** Approve a fork pull request's build: it then runs, without secrets. */
export function ApproveButton({ build }: { build: Build }) {
  const qc = useQueryClient();
  const can = useCan();
  const approve = useMutation({
    mutationFn: () => call<Build>(api.POST("/builds/{build}/approve", { params: { path: { build: build.id } } })),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["builds", build.projectId] }),
  });
  if (build.status !== "awaiting_approval" || !can("deploy:preview")) return null;
  return (
    <>
      <button className="btn btn-small" title="This pull request comes from a fork. It builds without the project's secrets once approved." onClick={() => approve.mutate()} disabled={approve.isPending}>
        Approve fork build
      </button>
      <ErrorNote error={approve.error} />
    </>
  );
}
