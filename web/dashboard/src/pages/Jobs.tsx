// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// HTTP jobs (WP-19a): Vercel-style crons Ployd's scheduler sends to the
// production app with Authorization: Bearer $CRON_SECRET. A list, run now,
// pause, add a dashboard job, and each job's run history.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";

import { api, call, type Job, type JobRun } from "../api.ts";
import { ErrorNote, Loading, RepoBadge, StatusPill } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { useCan } from "../permissions.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

export function Jobs() {
  const p = useProjectContext();
  const can = useCan();
  const qc = useQueryClient();
  const [open, setOpen] = useState<string | undefined>();
  const key = ["jobs", p.id];
  const list = useQuery({
    queryKey: key,
    queryFn: () => call<{ items: Job[] }>(api.GET("/projects/{project}/jobs", { params: { path: { project: p.id } } })),
    refetchInterval: 5_000,
  });
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: key });
    void qc.invalidateQueries({ queryKey: ["job-runs"] });
  };
  const run = useMutation({
    mutationFn: (j: Job) => call<JobRun>(api.POST("/jobs/{job}/runs", { params: { path: { job: j.id } } })),
    onSuccess: (_, j) => (setOpen(j.id), refresh()),
  });
  const toggle = useMutation({
    mutationFn: (j: Job) => call<Job>(api.PATCH("/jobs/{job}", { params: { path: { job: j.id } }, body: { enabled: !j.enabled } })),
    onSuccess: refresh,
  });
  const del = useMutation({
    mutationFn: (j: Job) => call<unknown>(api.DELETE("/jobs/{job}", { params: { path: { job: j.id } } })),
    onSuccess: refresh,
  });

  return (
    <div className="stack">
      <div className="muted small">
        Each job sends a request to a path of the production app on its schedule (UTC unless a time zone is set), with <span className="mono">Authorization: Bearer $CRON_SECRET</span>, as Vercel crons do. A run still going when the next is due is skipped. Jobs in ployd.toml follow the production release.
      </div>
      <section className="card" aria-label="Jobs">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorNote error={list.error} />
        ) : list.data.items.length === 0 ? (
          <div className="pad muted">No jobs yet. Add [[jobs]] to ployd.toml, or add one below.</div>
        ) : (
          <table className="table" aria-label="Jobs">
            <thead>
              <tr>
                <th>Name</th>
                <th>Schedule</th>
                <th>Path</th>
                <th>Last run</th>
                <th>Next run</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.data.items.map((j) => (
                <tr key={j.id} data-job={j.name}>
                  <td>
                    <button className="btn btn-link strong" aria-expanded={open === j.id} onClick={() => setOpen(open === j.id ? undefined : j.id)}>
                      {j.name}
                    </button>
                    {j.definedInRepo && <RepoBadge />}
                    {!j.enabled && <span className="badge badge-warn">paused</span>}
                  </td>
                  <td className="mono">
                    {j.schedule ?? <span className="muted">on demand</span>}
                    {j.timeZone && j.timeZone !== "UTC" && <span className="muted small"> {j.timeZone}</span>}
                  </td>
                  <td className="mono">{j.type === "http" ? `${j.method ?? "GET"} ${j.path ?? ""}` : `$ ${j.command ?? ""}`}</td>
                  <td>{j.lastRun ? <><StatusPill status={j.lastRun.status} /> <span className="muted small">{ago(j.lastRun.startedAt)}</span></> : <span className="muted">never</span>}</td>
                  <td className="muted small">{j.nextRunAt ? new Date(j.nextRunAt).toLocaleString() : ""}</td>
                  <td className="actions">
                    {can("jobs:run") && (
                      <button className="btn btn-small" disabled={run.isPending} onClick={() => run.mutate(j)}>
                        Run now
                      </button>
                    )}
                    {can("jobs:edit") && (
                      <button className="btn btn-small btn-ghost" onClick={() => toggle.mutate(j)}>
                        {j.enabled ? "Pause" : "Resume"}
                      </button>
                    )}
                    {can("jobs:edit") && !j.definedInRepo && (
                      <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Delete job ${j.name} and its history?`) && del.mutate(j)}>
                        Delete
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <ErrorNote error={run.error ?? toggle.error ?? del.error} />
      </section>
      {open && list.data?.items.some((j) => j.id === open) && <History job={list.data.items.find((j) => j.id === open)!} />}
      {can("jobs:edit") && <AddJob projectId={p.id} onSaved={refresh} />}
    </div>
  );
}

function bytes(n?: number): string {
  if (n === undefined) return "";
  return n < 1024 ? `${n} B` : n < 1024 * 1024 ? `${(n / 1024).toFixed(1)} KB` : `${(n / 1024 / 1024).toFixed(1)} MB`;
}

function History({ job }: { job: Job }) {
  const runs = useQuery({
    queryKey: ["job-runs", job.id],
    queryFn: () => call<{ items: JobRun[] }>(api.GET("/jobs/{job}/runs", { params: { path: { job: job.id }, query: { limit: 50 } } })),
    refetchInterval: (q) => (q.state.data?.items.some((r) => r.status === "running") ? 1_000 : 10_000),
  });
  const [shown, setShown] = useState<string | undefined>();
  return (
    <section className="card" aria-label={`History of ${job.name}`}>
      <div className="pad strong">History of {job.name}</div>
      {runs.isPending ? (
        <Loading />
      ) : runs.error ? (
        <ErrorNote error={runs.error} />
      ) : runs.data.items.length === 0 ? (
        <div className="pad muted">No runs yet.</div>
      ) : (
        <table className="table" aria-label="Runs">
          <thead>
            <tr>
              <th>Status</th>
              <th>Started</th>
              <th>Trigger</th>
              <th>Duration</th>
              <th>HTTP</th>
              <th>Size</th>
              <th>Detail</th>
            </tr>
          </thead>
          <tbody>
            {runs.data.items.map((r) => (
              <tr key={r.id} data-run={r.id}>
                <td>
                  <StatusPill status={r.status} />
                </td>
                <td className="muted small">{new Date(r.startedAt).toLocaleString()}</td>
                <td>{r.trigger}</td>
                <td>{r.durationMs !== undefined ? `${r.durationMs} ms` : ""}</td>
                <td className="mono">{r.httpStatus ?? (r.exitCode !== undefined ? `exit ${r.exitCode}` : "")}</td>
                <td>{bytes(r.responseBytes)}</td>
                <td className="small">
                  {r.error && <span className="muted">{r.error}</span>}
                  {r.responseExcerpt && (
                    <>
                      {" "}
                      <button className="btn btn-link small" onClick={() => setShown(shown === r.id ? undefined : r.id)}>
                        {shown === r.id ? "Hide response" : "Response"}
                      </button>
                      {shown === r.id && <pre className="mono small">{r.responseExcerpt}</pre>}
                    </>
                  )}
                  {r.log && (
                    <>
                      {" "}
                      <button className="btn btn-link small" onClick={() => setShown(shown === r.id ? undefined : r.id)}>
                        {shown === r.id ? "Hide output" : "Output"}
                      </button>
                      {shown === r.id && <pre className="mono small">{r.log}</pre>}
                    </>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}

function AddJob({ projectId, onSaved }: { projectId: string; onSaved: () => void }) {
  const [name, setName] = useState("");
  const [schedule, setSchedule] = useState("");
  const [path, setPath] = useState("/api/cron/");
  const [timeZone, setTimeZone] = useState("UTC");
  const add = useMutation({
    mutationFn: () =>
      call<Job>(
        api.POST("/projects/{project}/jobs", {
          params: { path: { project: projectId } },
          body: { name, type: "http", path, schedule: schedule.trim() || undefined, timeZone: timeZone.trim() || undefined },
        }),
      ),
    onSuccess: () => {
      setName("");
      setSchedule("");
      onSaved();
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    add.mutate();
  };
  return (
    <form className="card pad stack" aria-label="Add a job" onSubmit={submit}>
      <div className="strong">Add a job</div>
      <div className="row gap">
        <label>
          Name
          <input value={name} onChange={(e) => setName(e.target.value)} placeholder="refresh-cache" required />
        </label>
        <label>
          Schedule (cron)
          <input className="mono" value={schedule} onChange={(e) => setSchedule(e.target.value)} placeholder="*/30 * * * *" />
        </label>
        <label>
          Time zone
          <input value={timeZone} onChange={(e) => setTimeZone(e.target.value)} />
        </label>
        <label>
          Path
          <input className="mono" value={path} onChange={(e) => setPath(e.target.value)} required />
        </label>
      </div>
      <div className="row gap">
        <button className="btn btn-primary" type="submit" disabled={add.isPending}>
          Add job
        </button>
        <span className="muted small">Leave the schedule empty for a job you only run by hand.</span>
      </div>
      <ErrorNote error={add.error} />
    </form>
  );
}
