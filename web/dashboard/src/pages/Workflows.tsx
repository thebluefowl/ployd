// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Workflows of a team (WP-25 c): the list with an enabled switch and the
// last run, and each workflow's run history with its step attempts. Writing
// needs workflows:edit; the API checks it again.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { Link, useParams } from "react-router";

import { api, call, type Workflow, type WorkflowRun } from "../api.ts";
import { useTeam } from "../App.tsx";
import { ErrorNote, Loading, StatusPill } from "../components/ui.tsx";
import { ago, duration } from "../format.ts";
import { useCan } from "../permissions.tsx";
import { describeCron } from "./WorkflowBuilder.tsx";

export function triggerSummary(t: Workflow["trigger"]): string {
  switch (t.type) {
    case "webhook":
      return "webhook";
    case "event":
      return `event: ${(t.events ?? []).join(", ") || "any"}`;
    case "cron":
      return `cron: ${t.schedule ?? ""} (${describeCron(t.schedule ?? "")})`;
    default:
      return "manual";
  }
}

function LastRun({ id }: { id: string }) {
  const runs = useQuery({
    queryKey: ["workflow-runs", id, "last"],
    queryFn: () => call<{ items: WorkflowRun[] }>(api.GET("/workflows/{workflow}/runs", { params: { path: { workflow: id }, query: { limit: 1 } } })),
    refetchInterval: 10_000,
  });
  const last = runs.data?.items[0];
  if (!last) return <span className="muted">{runs.isPending ? "…" : "never run"}</span>;
  return (
    <>
      <StatusPill status={last.status} /> <span className="small muted">{ago(last.startedAt)}</span>
    </>
  );
}

export function Workflows() {
  const { teamId } = useTeam();
  const can = useCan();
  const qc = useQueryClient();
  const list = useQuery({
    queryKey: ["workflows", teamId],
    enabled: teamId !== "",
    queryFn: () => call<{ items: Workflow[] }>(api.GET("/teams/{team}/workflows", { params: { path: { team: teamId } } })),
  });
  const refresh = () => void qc.invalidateQueries({ queryKey: ["workflows"] });
  // PUT replaces the workflow and deletes the secrets not sent: keep every stored one (empty value).
  const toggle = useMutation({
    mutationFn: (w: Workflow) =>
      call<Workflow>(
        api.PUT("/workflows/{workflow}", { params: { path: { workflow: w.id } }, body: { name: w.name, enabled: !w.enabled, trigger: w.trigger, steps: w.steps, secrets: Object.fromEntries(w.secretNames.map((n) => [n, ""])) } }),
      ),
    onSuccess: refresh,
  });
  const del = useMutation({
    mutationFn: (w: Workflow) => call<unknown>(api.DELETE("/workflows/{workflow}", { params: { path: { workflow: w.id } } })),
    onSuccess: refresh,
  });
  const edit = can("workflows:edit");
  return (
    <div className="stack">
      <div className="row gap">
        <h1 className="grow">Workflows</h1>
        {edit && (
          <Link className="btn btn-primary" to="/workflows/new">
            New workflow
          </Link>
        )}
      </div>
      <div className="muted small">A workflow starts on a webhook, a Ployd event or a schedule (or by hand) and runs its steps in order.</div>
      <section className="card" aria-label="Workflows">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorNote error={list.error} />
        ) : list.data.items.length === 0 ? (
          <div className="pad muted">No workflows yet.</div>
        ) : (
          <table className="table" aria-label="Workflows">
            <thead>
              <tr>
                <th>Name</th>
                <th>Enabled</th>
                <th>Trigger</th>
                <th>Last run</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.data.items.map((w) => (
                <tr key={w.id} data-workflow={w.name}>
                  <td className="strong">
                    <Link to={`/workflows/${w.id}`}>{w.name}</Link>
                  </td>
                  <td>
                    <input type="checkbox" aria-label={`Enable ${w.name}`} checked={w.enabled} disabled={!edit || toggle.isPending} onChange={() => toggle.mutate(w)} />
                  </td>
                  <td className="mono small">{triggerSummary(w.trigger)}</td>
                  <td>
                    <LastRun id={w.id} />
                  </td>
                  <td className="row gap">
                    <Link className="btn btn-small" to={`/workflows/${w.id}/runs`}>
                      Runs
                    </Link>
                    {edit && (
                      <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Delete ${w.name}?`) && del.mutate(w)}>
                        Delete
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <ErrorNote error={toggle.error ?? del.error} />
      </section>
    </div>
  );
}

const json = (v: unknown) => <pre className="mono small">{JSON.stringify(v, null, 2)}</pre>;

/** One run: its trigger input and result, and every step attempt with its (redacted) input and output. */
export function RunDetail({ runId }: { runId: string }) {
  const run = useQuery({
    queryKey: ["workflow-run", runId],
    queryFn: () => call<WorkflowRun>(api.GET("/workflow-runs/{workflowRun}", { params: { path: { workflowRun: runId } } })),
    refetchInterval: (q) => (q.state.data?.status === "running" ? 2_000 : false),
  });
  if (run.isPending) return <Loading />;
  if (run.error) return <ErrorNote error={run.error} />;
  const r = run.data;
  return (
    <section className="card pad stack" aria-label="Run detail">
      <div className="row gap">
        <StatusPill status={r.status} />
        <span className="small muted">
          v{r.version} via {r.triggerKind}, started {ago(r.startedAt)}
          {r.finishedAt && `, took ${duration(r.startedAt, r.finishedAt)}`}
        </span>
      </div>
      {r.error && <div className="note note-bad">{r.error}</div>}
      {r.input && (
        <details>
          <summary>Trigger input</summary>
          {json(r.input)}
        </details>
      )}
      {r.output && Object.keys(r.output).length > 0 && (
        <details>
          <summary>Output</summary>
          {json(r.output)}
        </details>
      )}
      <table className="table" aria-label="Step attempts">
        <thead>
          <tr>
            <th>Step</th>
            <th>Attempt</th>
            <th>Status</th>
            <th>Details</th>
          </tr>
        </thead>
        <tbody>
          {(r.attempts ?? []).map((a) => (
            <tr key={`${a.step}-${a.attempt}`} data-step={a.step}>
              <td className="mono strong">{a.step}</td>
              <td>{a.attempt}</td>
              <td>
                <StatusPill status={a.status} />
              </td>
              <td>
                {a.error && <div className="warn-text small">{a.error}</div>}
                <details>
                  <summary className="small">Input and output</summary>
                  {json({ input: a.input, output: a.output })}
                </details>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      <div className="small muted">Secrets are redacted.</div>
    </section>
  );
}

export function WorkflowRuns() {
  const { workflowId = "" } = useParams();
  const can = useCan();
  const qc = useQueryClient();
  const [open, setOpen] = useState<string | undefined>();
  const [body, setBody] = useState("");
  const [bad, setBad] = useState<string | undefined>();
  const wf = useQuery({
    queryKey: ["workflow", workflowId],
    queryFn: () => call<Workflow>(api.GET("/workflows/{workflow}", { params: { path: { workflow: workflowId } } })),
  });
  const runs = useQuery({
    queryKey: ["workflow-runs", workflowId],
    queryFn: () => call<{ items: WorkflowRun[] }>(api.GET("/workflows/{workflow}/runs", { params: { path: { workflow: workflowId } } })),
    refetchInterval: 5_000,
  });
  const run = useMutation({
    mutationFn: (b?: Record<string, unknown>) => call<WorkflowRun>(api.POST("/workflows/{workflow}/runs", { params: { path: { workflow: workflowId } }, body: b })),
    onSuccess: (r) => (setOpen(r.id), void qc.invalidateQueries({ queryKey: ["workflow-runs"] })),
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setBad(undefined);
    try {
      const b: unknown = body.trim() === "" ? undefined : JSON.parse(body);
      if (b !== undefined && (typeof b !== "object" || b === null || Array.isArray(b))) throw new Error("not an object");
      run.mutate(b as Record<string, unknown> | undefined);
    } catch {
      setBad("The trigger body must be a JSON object.");
    }
  };
  return (
    <div className="stack">
      <div className="row gap">
        <h1 className="grow">{wf.data?.name ?? "Workflow"}: runs</h1>
        <Link className="btn" to={`/workflows/${workflowId}`}>
          Edit
        </Link>
        <Link className="btn btn-ghost" to="/workflows">
          Back
        </Link>
      </div>
      {can("workflows:edit") && (
        <form className="card pad form" aria-label="Run now" onSubmit={submit}>
          <label>
            Trigger body (JSON, optional): becomes {"{{trigger.body}}"}
            <textarea className="mono" rows={2} value={body} onChange={(e) => setBody(e.target.value)} placeholder='{"name": "test"}' />
          </label>
          {bad && (
            <span className="small warn-text" role="alert">
              {bad}
            </span>
          )}
          <div className="row gap">
            <button className="btn btn-primary" type="submit" disabled={run.isPending}>
              Run now
            </button>
          </div>
          <ErrorNote error={run.error} />
        </form>
      )}
      <section className="card" aria-label="Runs">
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
                <th>Trigger</th>
                <th>Version</th>
                <th>Started</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {runs.data.items.map((r) => (
                <tr key={r.id} data-run={r.id}>
                  <td>
                    <StatusPill status={r.status} />
                  </td>
                  <td>{r.triggerKind}</td>
                  <td>v{r.version}</td>
                  <td className="small muted">{ago(r.startedAt)}</td>
                  <td>
                    <button className="btn btn-small" onClick={() => setOpen(open === r.id ? undefined : r.id)}>
                      {open === r.id ? "Hide" : "Details"}
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>
      {open && <RunDetail runId={open} />}
    </div>
  );
}
