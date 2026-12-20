// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The workflow editor (WP-25 c): a trigger, an ordered list of steps with a
// form per step type (nested lists for branch and for_each), and the
// workflow's write-only secrets. The server validates on save; its 400
// message names the step and is shown as it is.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";
import { Link, useNavigate, useParams } from "react-router";

import { api, call, type Workflow, type WorkflowInput, type WorkflowStep, type WorkflowTrigger } from "../api.ts";
import { useTeam } from "../App.tsx";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { useCan } from "../permissions.tsx";

type Kind = "text" | "area" | "code" | "number" | "json" | "select" | "steps";
/** `when` limits a field to some values of the step's action; `required` follows internal/workflows Validate. */
export interface Field {
  key: string;
  label: string;
  kind?: Kind;
  options?: string[];
  /** A select that may be left unset (the first option is then ""). */
  optional?: boolean;
  required?: boolean;
  when?: string[];
  hint?: string;
}

const METHODS = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"];
const action = (...options: string[]): Field => ({ key: "action", label: "Action", kind: "select", options, required: true });
/** The input form of each step type (see WorkflowStep in contracts/openapi.yaml and Validate in internal/workflows). */
export const FIELDS: Record<string, Field[]> = {
  http: [
    { key: "url", label: "URL", required: true, hint: "http:// or https://, or a {{template}}." },
    { key: "method", label: "Method", kind: "select", options: METHODS },
    { key: "headers", label: "Headers (JSON object of strings)", kind: "json" },
    { key: "body", label: "Body (text or JSON)", kind: "json" },
  ],
  slack: [
    { key: "url", label: "Webhook URL", required: true, hint: "Usually {{secrets.SLACK_URL}}." },
    { key: "text", label: "Text", kind: "area", required: true },
  ],
  email: [
    { key: "to", label: "To", required: true, hint: "An address or a comma-separated list." },
    { key: "subject", label: "Subject", required: true },
    { key: "body", label: "Body", kind: "area", required: true },
  ],
  github: [
    action("create_issue", "comment", "commit_status"),
    { key: "repo", label: "Repository", required: true, hint: "owner/name of one of the team's projects." },
    { key: "title", label: "Title", required: true, when: ["create_issue"] },
    { key: "body", label: "Body", kind: "area", when: ["create_issue"] },
    { key: "labels", label: "Labels (JSON list)", kind: "json", when: ["create_issue"] },
    { key: "number", label: "Issue or PR number", required: true, when: ["comment"] },
    { key: "body", label: "Comment", kind: "area", required: true, when: ["comment"] },
    { key: "sha", label: "Commit SHA", required: true, when: ["commit_status"] },
    { key: "state", label: "State", kind: "select", options: ["pending", "success", "failure", "error"], required: true, when: ["commit_status"] },
    { key: "context", label: "Context", when: ["commit_status"] },
    { key: "description", label: "Description", when: ["commit_status"] },
    { key: "targetUrl", label: "Target URL", when: ["commit_status"] },
  ],
  ployd: [
    action("deploy", "rollback", "run_job"),
    { key: "projectId", label: "Project ID", required: true, when: ["deploy"] },
    { key: "environmentId", label: "Environment ID", required: true, when: ["rollback"] },
    { key: "releaseId", label: "Release ID", required: true, when: ["rollback"] },
    { key: "jobId", label: "Job ID", required: true, when: ["run_job"] },
  ],
  filter: [
    { key: "condition", label: "Condition (JSONata)", kind: "code", hint: "Or leave it empty and use left, operator and right. False ends the run as filtered." },
    { key: "left", label: "Left" },
    { key: "op", label: "Operator", kind: "select", options: ["eq", "ne", "contains", "gt", "lt", "exists"], optional: true },
    { key: "right", label: "Right" },
  ],
  branch: [
    { key: "condition", label: "Condition (JSONata)", kind: "code", required: true },
    { key: "then", label: "Then", kind: "steps", required: true },
    { key: "else", label: "Else", kind: "steps" },
  ],
  for_each: [
    { key: "items", label: "Items", kind: "json", required: true, hint: "A list (at most 100), or a reference such as {{trigger.body.items}}. Steps see {{item}} and {{index}}." },
    { key: "steps", label: "Steps", kind: "steps", required: true },
  ],
  delay: [{ key: "seconds", label: "Seconds (at most 86400)", kind: "number", required: true }],
  transform: [{ key: "expression", label: "Expression (JSONata)", kind: "code", required: true, hint: "Reads trigger and steps; the output is result." }],
  javascript: [
    { key: "code", label: "Code (a function body returning a JSON value)", kind: "code", required: true, hint: "Reads input; runs in QuickJS for at most 2 s, no network or filesystem." },
    { key: "input", label: "Input (JSON)", kind: "json" },
  ],
};
/** The fields of a step that apply to its action. */
export const fieldsOf = (type: string, input?: Record<string, unknown>): Field[] => (FIELDS[type] ?? []).filter((f) => !f.when || f.when.includes(String(input?.action)));
const TYPES = Object.keys(FIELDS);
const NESTED_TYPES = TYPES.filter((t) => !["delay", "branch", "for_each"].includes(t));
const EVENTS = ["build.*", "build.succeeded", "build.failed", "deploy.succeeded", "deploy.failed", "release.*", "preview.*", "job.run.finished", "alert.fired", "alert.resolved", "domain.*"];

let seq = 0;
/** A new step of a type, with its select fields set and an id not yet in `taken`. */
export function blankStep(type: string, taken: string[]): WorkflowStep {
  let id: string;
  do id = `${type}${++seq}`;
  while (taken.includes(id));
  const input: Record<string, unknown> = {};
  for (const f of FIELDS[type]) {
    if (f.kind === "select" && !f.optional) input[f.key] = f.options![0];
    if (f.kind === "steps" && f.key !== "else") input[f.key] = [];
  }
  return { id, type, input };
}

/** Five-field cron or macro in words, for the few shapes people write most. */
export function describeCron(spec: string): string {
  const s = spec.trim();
  const macros: Record<string, string> = { "@hourly": "every hour", "@daily": "every day at 00:00", "@midnight": "every day at 00:00", "@weekly": "every Sunday at 00:00", "@monthly": "on the 1st of each month at 00:00", "@yearly": "every year on January 1st", "@annually": "every year on January 1st" };
  if (macros[s]) return macros[s];
  const f = s.split(/\s+/);
  if (f.length !== 5) return "Five fields: minute hour day-of-month month day-of-week.";
  const [m, h, dom, mon, dow] = f;
  const every = /^\*\/(\d+)$/.exec(m);
  if (every && h === "*" && dom === "*" && mon === "*" && dow === "*") return `every ${every[1]} minutes`;
  if (/^\d+$/.test(m) && /^\d+$/.test(h)) {
    const at = `${h.padStart(2, "0")}:${m.padStart(2, "0")}`;
    if (dom === "*" && mon === "*" && dow === "*") return `every day at ${at}`;
    if (dom === "*" && mon === "*" && /^[0-6]$/.test(dow)) return `every ${["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"][Number(dow)]} at ${at}`;
  }
  if (/^\d+$/.test(m) && h === "*" && dom === "*" && mon === "*" && dow === "*") return `every hour at minute ${m}`;
  return "a custom schedule";
}

/** Drops empty strings, lists and unset values, so the server sees only what was filled in. */
/** A step without the inputs its type or action does not use (left over from changing either). */
export function clean(s: WorkflowStep): WorkflowStep {
  const keep = new Set(fieldsOf(s.type, s.input).map((f) => f.key));
  const input = Object.fromEntries(Object.entries(s.input ?? {}).filter(([k]) => keep.has(k)).map(([k, v]) => [k, Array.isArray(v) && FIELDS[s.type].find((f) => f.key === k)?.kind === "steps" ? (v as WorkflowStep[]).map(clean) : v]));
  return { ...s, input };
}

export function prune(v: unknown): unknown {
  if (Array.isArray(v)) return v.map(prune);
  if (v && typeof v === "object") return Object.fromEntries(Object.entries(v).filter(([, x]) => x !== "" && x !== undefined && !(Array.isArray(x) && x.length === 0)).map(([k, x]) => [k, prune(x)]));
  return v;
}

/** A JSON value in a text box: valid JSON is stored parsed, anything else (a {{template}}) as the text. */
function JsonField({ label, value, onChange }: { label: string; value: unknown; onChange: (v: unknown) => void }) {
  const [text, setText] = useState(value === undefined ? "" : typeof value === "string" ? value : JSON.stringify(value));
  return (
    <textarea
      className="mono"
      rows={2}
      aria-label={label}
      value={text}
      onChange={(e) => {
        setText(e.target.value);
        try {
          onChange(e.target.value.trim() === "" ? undefined : JSON.parse(e.target.value));
        } catch {
          onChange(e.target.value);
        }
      }}
    />
  );
}

function FieldInput({ f, value, onChange }: { f: Field; value: unknown; onChange: (v: unknown) => void }) {
  const str = typeof value === "string" || typeof value === "number" ? String(value) : "";
  switch (f.kind) {
    case "select":
      return (
        <select aria-label={f.label} value={str} onChange={(e) => onChange(e.target.value)}>
          {f.optional && <option value="" />}
          {f.options!.map((o) => (
            <option key={o}>{o}</option>
          ))}
        </select>
      );
    case "area":
    case "code":
      return <textarea className={f.kind === "code" ? "mono" : undefined} rows={f.kind === "code" ? 5 : 3} aria-label={f.label} value={str} spellCheck={f.kind !== "code"} onChange={(e) => onChange(e.target.value)} />;
    case "number":
      return <input type="number" min={0} aria-label={f.label} value={str} onChange={(e) => onChange(e.target.value === "" ? undefined : Number(e.target.value))} />;
    case "json":
      return <JsonField label={f.label} value={value} onChange={onChange} />;
    case "steps":
      return <StepList label={f.label} steps={(Array.isArray(value) ? value : []) as WorkflowStep[]} onChange={onChange} nested />;
    default:
      return <input className="mono" aria-label={f.label} value={str} onChange={(e) => onChange(e.target.value)} />;
  }
}

/** An ordered list of steps; `nested` ones are inside a branch or for_each, with no retries or flow steps. */
export function StepList({ label, steps, onChange, nested, readOnly }: { label: string; steps: WorkflowStep[]; onChange: (s: WorkflowStep[]) => void; nested?: boolean; readOnly?: boolean }) {
  const [type, setType] = useState("http");
  const set = (i: number, s: WorkflowStep) => onChange(steps.map((x, j) => (j === i ? s : x)));
  const move = (i: number, d: number) => {
    const a = [...steps];
    [a[i], a[i + d]] = [a[i + d], a[i]];
    onChange(a);
  };
  const types = nested ? NESTED_TYPES : TYPES;
  return (
    <div className="stack" role="group" aria-label={label}>
      {steps.map((s, i) => (
        <section key={i} className="card pad form" aria-label={`Step ${s.id}`}>
          <div className="row gap">
            <span className="strong">{i + 1}.</span>
            <label>
              ID
              <input className="mono" value={s.id} onChange={(e) => set(i, { ...s, id: e.target.value })} />
            </label>
            <label>
              Type
              <select
                value={s.type}
                onChange={(e) => {
                  const b = blankStep(e.target.value, steps.map((x) => x.id));
                  set(i, { ...s, type: e.target.value, input: b.input });
                }}
              >
                {types.map((t) => (
                  <option key={t}>{t}</option>
                ))}
              </select>
            </label>
            {!nested && (
              <label>
                Retries
                <input type="number" min={0} max={5} placeholder="3" value={s.retries ?? ""} onChange={(e) => set(i, { ...s, retries: e.target.value === "" ? undefined : Number(e.target.value) })} />
              </label>
            )}
            <span className="spacer" />
            <button className="btn btn-small" type="button" aria-label={`Move ${s.id} up`} disabled={i === 0} onClick={() => move(i, -1)}>
              Up
            </button>
            <button className="btn btn-small" type="button" aria-label={`Move ${s.id} down`} disabled={i === steps.length - 1} onClick={() => move(i, 1)}>
              Down
            </button>
            <button className="btn btn-small btn-danger-ghost" type="button" aria-label={`Remove ${s.id}`} onClick={() => onChange(steps.filter((_, j) => j !== i))}>
              Remove
            </button>
          </div>
          {fieldsOf(s.type, s.input).map((f) => (
            <div key={`${f.key}-${f.when}`} className="field">
              <span className="strong small">
                {f.label}
                {f.required && " *"}
              </span>
              <FieldInput f={f} value={s.input?.[f.key]} onChange={(v) => set(i, { ...s, input: { ...s.input, [f.key]: v } })} />
              {f.hint && <span className="small muted">{f.hint}</span>}
            </div>
          ))}
        </section>
      ))}
      {steps.length === 0 && <div className="muted small">No steps yet.</div>}
      {!readOnly && (
        <div className="row gap">
          <select aria-label={`${label}: step type`} value={type} onChange={(e) => setType(e.target.value)}>
            {types.map((t) => (
              <option key={t}>{t}</option>
            ))}
          </select>
          <button className="btn" type="button" onClick={() => onChange([...steps, blankStep(type, steps.map((x) => x.id))])}>
            Add step
          </button>
        </div>
      )}
    </div>
  );
}

const blankTrigger: WorkflowTrigger = { type: "manual" };

/** The trigger form; a saved webhook shows its URL. */
function TriggerForm({ t, onChange, hookUrl, secretNames }: { t: WorkflowTrigger; onChange: (t: WorkflowTrigger) => void; hookUrl?: string; secretNames: string[] }) {
  const set = (p: Partial<WorkflowTrigger>) => onChange({ ...t, ...p });
  return (
    <section className="card pad form" aria-label="Trigger">
      <h2>Trigger</h2>
      <label>
        Starts when
        <select value={t.type} onChange={(e) => onChange({ type: e.target.value as WorkflowTrigger["type"] })}>
          <option value="manual">I run it (manual)</option>
          <option value="webhook">A webhook is called</option>
          <option value="event">A Ployd event happens</option>
          <option value="cron">On a schedule (cron)</option>
        </select>
      </label>
      {t.type === "webhook" && (
        <>
          <div className="small">
            Hook URL: {hookUrl ? <span className="mono">{hookUrl}</span> : <span className="muted">shown after the first save</span>}
          </div>
          <label>
            HMAC secret (a workflow secret, optional)
            <select value={t.hmacSecret ?? ""} onChange={(e) => set({ hmacSecret: e.target.value || undefined })}>
              <option value="">No signature check</option>
              {secretNames.map((n) => (
                <option key={n}>{n}</option>
              ))}
            </select>
          </label>
          <label>
            Signature header
            <input className="mono" value={t.signatureHeader ?? ""} placeholder="X-Ployd-Signature" onChange={(e) => set({ signatureHeader: e.target.value || undefined })} />
          </label>
          <div className="small muted">
            To sign deliveries: add a secret below, pick it here, and send the hex HMAC-SHA256 of the request body in the header. The body is {"{{trigger.body}}"}.
          </div>
        </>
      )}
      {t.type === "event" && (
        <>
          <label>
            Event types (comma-separated)
            <input className="mono" list="wf-events" value={(t.events ?? []).join(", ")} placeholder="deploy.failed, build.*" onChange={(e) => set({ events: e.target.value.split(",").map((x) => x.trim()).filter(Boolean) })} />
            <datalist id="wf-events">
              {EVENTS.map((x) => (
                <option key={x} value={x} />
              ))}
            </datalist>
          </label>
          <label>
            Project ID (optional)
            <input className="mono" value={t.projectId ?? ""} onChange={(e) => set({ projectId: e.target.value || undefined })} />
          </label>
          <div className="small muted">A type is exact or a prefix like build.*. The event is {"{{trigger.body}}"}.</div>
        </>
      )}
      {t.type === "cron" && (
        <>
          <div className="row gap">
            <label>
              Schedule
              <input className="mono" value={t.schedule ?? ""} placeholder="*/30 * * * *" onChange={(e) => set({ schedule: e.target.value })} />
            </label>
            <label>
              Time zone
              <input className="mono" value={t.timeZone ?? ""} placeholder="UTC" onChange={(e) => set({ timeZone: e.target.value || undefined })} />
            </label>
          </div>
          {t.schedule && <div className="small muted">Runs {describeCron(t.schedule)}.</div>}
        </>
      )}
    </section>
  );
}

/** Secrets by name; a value is write-only and an empty one keeps the stored value. */
function SecretsForm({ secrets, stored, onChange }: { secrets: Record<string, string>; stored: string[]; onChange: (s: Record<string, string>) => void }) {
  const [name, setName] = useState("");
  const add = () => {
    if (name === "" || name in secrets) return;
    onChange({ ...secrets, [name]: "" });
    setName("");
  };
  return (
    <section className="card pad form" aria-label="Secrets">
      <h2>Secrets</h2>
      <div className="small muted">
        Refer to one as {"{{secrets.NAME}}"} in a step input. Values are encrypted and never shown again; leave a value empty to keep the stored one. Removing a name deletes it.
      </div>
      {Object.keys(secrets).map((n) => (
        <div key={n} className="row gap">
          <span className="mono strong">{n}</span>
          <input type="password" autoComplete="off" aria-label={`Value of ${n}`} placeholder={stored.includes(n) ? "unchanged" : "value"} value={secrets[n]} onChange={(e) => onChange({ ...secrets, [n]: e.target.value })} />
          <button className="btn btn-small btn-danger-ghost" type="button" aria-label={`Remove secret ${n}`} onClick={() => onChange(Object.fromEntries(Object.entries(secrets).filter(([k]) => k !== n)))}>
            Remove
          </button>
        </div>
      ))}
      <div className="row gap">
        <input className="mono" aria-label="New secret name" placeholder="SLACK_URL" value={name} onChange={(e) => setName(e.target.value)} />
        <button className="btn" type="button" onClick={add}>
          Add secret
        </button>
      </div>
    </section>
  );
}

/** The body of PUT/POST: names of kept secrets are sent with an empty value. */
export function toInput(f: { name: string; enabled: boolean; trigger: WorkflowTrigger; steps: WorkflowStep[]; secrets: Record<string, string> }): WorkflowInput {
  return { name: f.name.trim(), enabled: f.enabled, trigger: prune(f.trigger) as WorkflowTrigger, steps: prune(f.steps.map(clean)) as WorkflowStep[], secrets: f.secrets };
}

export const hookUrl = (id: string) => `${window.location.origin}/api/v1/hooks/${id}`;

export function WorkflowForm({ existing, saving, error, onSubmit }: { existing?: Workflow; saving?: boolean; error?: unknown; onSubmit: (b: WorkflowInput) => void }) {
  const can = useCan();
  const editable = can("workflows:edit");
  const [name, setName] = useState(existing?.name ?? "");
  const [enabled, setEnabled] = useState(existing?.enabled ?? false);
  const [trigger, setTrigger] = useState<WorkflowTrigger>(existing?.trigger ?? blankTrigger);
  const [steps, setSteps] = useState<WorkflowStep[]>(existing?.steps ?? []);
  const [secrets, setSecrets] = useState<Record<string, string>>(Object.fromEntries((existing?.secretNames ?? []).map((n) => [n, ""])));
  const submit = (e: FormEvent) => {
    e.preventDefault();
    onSubmit(toInput({ name, enabled, trigger, steps, secrets }));
  };
  return (
    <form className="stack" aria-label={existing ? `Edit ${existing.name}` : "New workflow"} onSubmit={submit}>
      <fieldset className="stack" disabled={!editable} style={{ border: 0, padding: 0, margin: 0 }}>
        <section className="card pad form">
          <label>
            Name
            <input value={name} maxLength={100} onChange={(e) => setName(e.target.value)} placeholder="Notify Slack when a deploy fails" required />
          </label>
          <label className="check">
            <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            Enabled (triggers start runs; you can always run it by hand)
          </label>
        </section>
        <TriggerForm t={trigger} onChange={setTrigger} hookUrl={existing ? hookUrl(existing.id) : undefined} secretNames={Object.keys(secrets)} />
        <section className="stack" aria-label="Steps">
          <h2>Steps</h2>
          <div className="small muted">
            Text inputs are templates: {"{{trigger.body.x}}"}, {"{{steps.<id>.output.x}}"}, {"{{secrets.NAME}}"}, and {"{{item}}"} and {"{{index}}"} inside a for_each. JSONata and JavaScript fields read trigger and steps directly, never secrets.
          </div>
          <StepList label="Workflow steps" steps={steps} onChange={setSteps} />
        </section>
        <SecretsForm secrets={secrets} stored={existing?.secretNames ?? []} onChange={setSecrets} />
      </fieldset>
      <ErrorNote error={error} />
      <div className="row gap">
        {editable && (
          <button className="btn btn-primary" type="submit" disabled={saving}>
            {existing ? "Save" : "Create workflow"}
          </button>
        )}
        {existing && <Link className="btn" to={`/workflows/${existing.id}/runs`}>Runs</Link>}
        <Link className="btn btn-ghost" to="/workflows">
          Back
        </Link>
      </div>
    </form>
  );
}

export function WorkflowBuilder() {
  const { workflowId } = useParams();
  const { teamId } = useTeam();
  const qc = useQueryClient();
  const nav = useNavigate();
  const wf = useQuery({
    queryKey: ["workflow", workflowId],
    enabled: !!workflowId,
    queryFn: () => call<Workflow>(api.GET("/workflows/{workflow}", { params: { path: { workflow: workflowId! } } })),
  });
  const save = useMutation({
    mutationFn: (body: WorkflowInput) =>
      workflowId ? call<Workflow>(api.PUT("/workflows/{workflow}", { params: { path: { workflow: workflowId } }, body })) : call<Workflow>(api.POST("/teams/{team}/workflows", { params: { path: { team: teamId } }, body })),
    onSuccess: (w) => {
      void qc.invalidateQueries({ queryKey: ["workflows"] });
      qc.setQueryData(["workflow", w.id], w);
      if (!workflowId) nav(`/workflows/${w.id}`);
    },
  });
  if (workflowId && wf.isPending) return <Loading />;
  if (wf.error) return <ErrorNote error={wf.error} />;
  // key: a saved version (or another workflow) resets the form to what the server holds.
  return <WorkflowForm key={`${wf.data?.id}-${wf.data?.updatedAt}`} existing={wf.data} saving={save.isPending} error={save.error} onSubmit={(b) => save.mutate(b)} />;
}
