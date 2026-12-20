// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Alert rules of an environment and the team's notification channels
// (WP-20 c). Writing needs project:admin; the API checks it again. Rules
// fire only with observability lite, full or external.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useState } from "react";

import { type AlertRule, type AlertRuleCreate, api, call, type MetricSeries, type NotificationChannel, type Schemas } from "../api.ts";
import { useTeam } from "../App.tsx";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { useCan } from "../permissions.tsx";
import { formatValue, useEnvChoice } from "./Observability.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

export const SERIES: MetricSeries[] = ["requests", "errors", "error_rate", "latency_p50", "latency_p95", "cpu", "memory"];
type Kind = Schemas["NotificationChannelKind"];

export interface RuleForm {
  name: string;
  series: MetricSeries;
  op: "gt" | "lt";
  threshold: string;
  forSeconds: string;
  severity: AlertRule["severity"];
  channelIds: string[];
  enabled: boolean;
}

/** Field errors by field name; empty when the form can be sent. */
export function validateRule(f: RuleForm): Partial<Record<"name" | "threshold" | "forSeconds" | "channelIds", string>> {
  const e: Partial<Record<"name" | "threshold" | "forSeconds" | "channelIds", string>> = {};
  if (f.name.trim() === "") e.name = "Name is required.";
  else if (f.name.length > 100) e.name = "Name is at most 100 characters.";
  if (f.threshold.trim() === "" || !Number.isFinite(Number(f.threshold))) e.threshold = "Threshold must be a number.";
  const s = Number(f.forSeconds);
  if (f.forSeconds.trim() === "" || !Number.isInteger(s) || s < 0 || s > 86_400) e.forSeconds = "Duration is a whole number of seconds, 0 to 86400.";
  if (f.channelIds.length > 20) e.channelIds = "At most 20 channels.";
  return e;
}

const toBody = (f: RuleForm): AlertRuleCreate => ({ name: f.name.trim(), series: f.series, op: f.op, threshold: Number(f.threshold), forSeconds: Number(f.forSeconds), severity: f.severity, channelIds: f.channelIds, enabled: f.enabled });
const blank: RuleForm = { name: "", series: "error_rate", op: "gt", threshold: "", forSeconds: "60", severity: "warning", channelIds: [], enabled: true };
const fromRule = (r: AlertRule): RuleForm => ({ ...r, threshold: String(r.threshold), forSeconds: String(r.forSeconds) });

const SEVERITY_TONE = { info: "info", warning: "warn", critical: "bad" } as const;

const channelsKey = (teamId: string) => ["notification-channels", teamId];
function useChannels(teamId: string) {
  return useQuery({
    queryKey: channelsKey(teamId),
    queryFn: () => call<{ items: NotificationChannel[] }>(api.GET("/teams/{team}/notification-channels", { params: { path: { team: teamId } } })),
    enabled: teamId !== "",
  });
}

/** Add or change a rule. */
export function RuleFormView({ existing, channels, saving, error, onSubmit, onCancel }: { existing?: AlertRule; channels: NotificationChannel[]; saving?: boolean; error?: unknown; onSubmit: (body: AlertRuleCreate) => void; onCancel?: () => void }) {
  const [f, setF] = useState<RuleForm>(existing ? fromRule(existing) : blank);
  const [shown, setShown] = useState(false);
  const errs = validateRule(f);
  const set = <K extends keyof RuleForm>(k: K, v: RuleForm[K]) => setF((s) => ({ ...s, [k]: v }));
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setShown(true);
    if (Object.keys(errs).length === 0) onSubmit(toBody(f));
  };
  const err = (k: keyof typeof errs) =>
    shown && errs[k] ? (
      <span className="small warn-text" role="alert">
        {errs[k]}
      </span>
    ) : null;
  return (
    <form className="card pad form" aria-label={existing ? `Edit ${existing.name}` : "Add an alert rule"} onSubmit={submit} noValidate>
      <div className="strong">{existing ? `Edit ${existing.name}` : "Add an alert rule"}</div>
      <label>
        Name
        <input value={f.name} maxLength={100} onChange={(e) => set("name", e.target.value)} aria-invalid={shown && !!errs.name} placeholder="High error rate" />
        {err("name")}
      </label>
      <div className="row gap">
        <label>
          Series
          <select value={f.series} onChange={(e) => set("series", e.target.value as MetricSeries)}>
            {SERIES.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        </label>
        <label>
          Fires while
          <select value={f.op} onChange={(e) => set("op", e.target.value as "gt" | "lt")}>
            <option value="gt">above</option>
            <option value="lt">below</option>
          </select>
        </label>
        <label>
          Threshold
          <input className="mono" inputMode="decimal" value={f.threshold} onChange={(e) => set("threshold", e.target.value)} aria-invalid={shown && !!errs.threshold} />
          {err("threshold")}
        </label>
        <label>
          For (seconds)
          <input className="mono" inputMode="numeric" value={f.forSeconds} onChange={(e) => set("forSeconds", e.target.value)} aria-invalid={shown && !!errs.forSeconds} />
          {err("forSeconds")}
        </label>
        <label>
          Severity
          <select value={f.severity} onChange={(e) => set("severity", e.target.value as RuleForm["severity"])}>
            <option value="info">info</option>
            <option value="warning">warning</option>
            <option value="critical">critical</option>
          </select>
        </label>
      </div>
      <div className="small muted">
        Units: requests and errors per second, error_rate 0 to 1, latency in seconds, cpu in cores, memory in bytes.
      </div>
      <fieldset className="radio-group">
        <legend>Notify</legend>
        <div className="pad">
          {channels.length === 0 && <span className="muted small">No channels yet: add one in the team settings.</span>}
          {channels.map((c) => (
            <label key={c.id} className="check">
              <input type="checkbox" checked={f.channelIds.includes(c.id)} onChange={(e) => set("channelIds", e.target.checked ? [...f.channelIds, c.id] : f.channelIds.filter((x) => x !== c.id))} />
              {c.name} <span className="muted small">({c.kind})</span>
            </label>
          ))}
          {err("channelIds")}
        </div>
      </fieldset>
      <label className="check">
        <input type="checkbox" checked={f.enabled} onChange={(e) => set("enabled", e.target.checked)} />
        Enabled
      </label>
      <div className="row gap">
        <button className="btn btn-primary" type="submit" disabled={saving}>
          {existing ? "Save" : "Add rule"}
        </button>
        {onCancel && (
          <button className="btn" type="button" onClick={onCancel}>
            Cancel
          </button>
        )}
      </div>
      <ErrorNote error={error} />
    </form>
  );
}

export function Alerts() {
  const p = useProjectContext();
  const { teamId } = useTeam();
  const can = useCan();
  const qc = useQueryClient();
  const { env, picker, loading, error } = useEnvChoice(p.id);
  const envId = env?.id ?? "";
  const key = ["alert-rules", envId];
  const rules = useQuery({
    queryKey: key,
    enabled: !!envId,
    queryFn: () => call<{ items: AlertRule[] }>(api.GET("/environments/{environment}/alert-rules", { params: { path: { environment: envId } } })),
    refetchInterval: 15_000,
  });
  const channels = useChannels(teamId);
  const [editing, setEditing] = useState<string | undefined>();
  const refresh = () => void qc.invalidateQueries({ queryKey: key });
  const create = useMutation({
    mutationFn: (body: AlertRuleCreate) => call<AlertRule>(api.POST("/environments/{environment}/alert-rules", { params: { path: { environment: envId } }, body })),
    onSuccess: refresh,
  });
  const update = useMutation({
    mutationFn: ({ id, body }: { id: string; body: AlertRuleCreate }) => call<AlertRule>(api.PATCH("/alert-rules/{alertRule}", { params: { path: { alertRule: id } }, body })),
    onSuccess: () => (setEditing(undefined), refresh()),
  });
  const del = useMutation({
    mutationFn: (r: AlertRule) => call<unknown>(api.DELETE("/alert-rules/{alertRule}", { params: { path: { alertRule: r.id } } })),
    onSuccess: refresh,
  });
  const admin = can("project:admin");
  const chans = channels.data?.items ?? [];
  if (loading) return <Loading />;
  if (error) return <ErrorNote error={error} />;
  const editRule = rules.data?.items.find((r) => r.id === editing);
  return (
    <div className="stack">
      <div className="row gap">{picker}</div>
      <div className="muted small">
        A rule watches one metric series and fires while it stays above or below the threshold for the set time. Rules are evaluated by Prometheus, so they fire only with observability lite, full or external. Channels are managed in the team settings.
      </div>
      <section className="card" aria-label="Alert rules">
        {rules.isPending ? (
          <Loading />
        ) : rules.error ? (
          <ErrorNote error={rules.error} />
        ) : rules.data.items.length === 0 ? (
          <div className="pad muted">No alert rules yet.</div>
        ) : (
          <table className="table" aria-label="Alert rules">
            <thead>
              <tr>
                <th>Name</th>
                <th>Condition</th>
                <th>Severity</th>
                <th>State</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {rules.data.items.map((r) => (
                <tr key={r.id} data-rule={r.name}>
                  <td className="strong">
                    {r.name}
                    {!r.enabled && <span className="badge">disabled</span>}
                  </td>
                  <td className="mono small">
                    {r.series} {r.op === "gt" ? ">" : "<"} {formatValue(r.series, r.threshold)} for {r.forSeconds}s
                  </td>
                  <td>
                    <span className={`pill pill-${SEVERITY_TONE[r.severity]}`}>{r.severity}</span>
                  </td>
                  <td>
                    <span className={`pill pill-${r.state === "firing" ? "bad" : "ok"}`} data-state={r.state}>
                      {r.state}
                    </span>
                    {r.state === "firing" && r.firingSince && <span className="small muted"> since {ago(r.firingSince)}</span>}
                  </td>
                  <td className="row gap">
                    {admin && (
                      <>
                        <button className="btn btn-small" onClick={() => setEditing(editing === r.id ? undefined : r.id)}>
                          Edit
                        </button>
                        <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Delete ${r.name}?`) && del.mutate(r)}>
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
        <ErrorNote error={del.error} />
      </section>
      {admin && editRule && <RuleFormView key={editRule.id} existing={editRule} channels={chans} saving={update.isPending} error={update.error} onSubmit={(body) => update.mutate({ id: editRule.id, body })} onCancel={() => setEditing(undefined)} />}
      {admin && !editRule && env && <RuleFormView channels={chans} saving={create.isPending} error={create.error} onSubmit={(body) => create.mutate(body)} />}
    </div>
  );
}

const TARGET: Record<Kind, { label: string; placeholder: string }> = {
  email: { label: "Addresses (comma-separated)", placeholder: "ops@example.com, oncall@example.com" },
  slack: { label: "Slack incoming webhook URL", placeholder: "https://hooks.slack.com/services/..." },
  webhook: { label: "Webhook URL", placeholder: "https://example.com/hooks/ployd" },
};

/** The team's notification channels (team settings). */
export function NotificationChannels({ teamId }: { teamId: string }) {
  const can = useCan();
  const qc = useQueryClient();
  const list = useChannels(teamId);
  const [name, setName] = useState("");
  const [kind, setKind] = useState<Kind>("email");
  const [target, setTarget] = useState("");
  const refresh = () => void qc.invalidateQueries({ queryKey: channelsKey(teamId) });
  const add = useMutation({
    mutationFn: () => call<NotificationChannel>(api.POST("/teams/{team}/notification-channels", { params: { path: { team: teamId } }, body: { name, kind, target: target.trim() } })),
    onSuccess: () => (setName(""), setTarget(""), refresh()),
  });
  const del = useMutation({
    mutationFn: (c: NotificationChannel) => call<unknown>(api.DELETE("/notification-channels/{channel}", { params: { path: { channel: c.id } } })),
    onSuccess: refresh,
  });
  const admin = can("project:admin");
  const submit = (e: FormEvent) => {
    e.preventDefault();
    add.mutate();
  };
  return (
    <section className="card" aria-label="Notification channels">
      <div className="card-head">
        <h2>Notification channels</h2>
      </div>
      {list.isPending ? (
        <Loading />
      ) : list.error ? (
        <ErrorNote error={list.error} />
      ) : list.data.items.length === 0 ? (
        <div className="pad muted">No channels yet. Alert rules notify the channels you pick.</div>
      ) : (
        <table className="table" aria-label="Channels">
          <thead>
            <tr>
              <th>Name</th>
              <th>Kind</th>
              <th>Target</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {list.data.items.map((c) => (
              <tr key={c.id} data-channel={c.name}>
                <td className="strong mono">{c.name}</td>
                <td>{c.kind}</td>
                <td className="mono small">{c.target}</td>
                <td>
                  {admin && (
                    <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Delete ${c.name}? Rules stop sending to it.`) && del.mutate(c)}>
                      Delete
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <ErrorNote error={del.error} />
      {admin && (
        <form className="pad form" aria-label="Add a channel" onSubmit={submit}>
          <label>
            Name
            <input className="mono" value={name} onChange={(e) => setName(e.target.value)} pattern="[a-z0-9-]{1,52}" title="Lowercase letters, digits and -, at most 52 characters" placeholder="oncall" required />
          </label>
          <label>
            Kind
            <select value={kind} onChange={(e) => setKind(e.target.value as Kind)}>
              <option value="email">Email</option>
              <option value="slack">Slack</option>
              <option value="webhook">Webhook</option>
            </select>
          </label>
          <label>
            {TARGET[kind].label}
            <input className="mono" type={kind === "email" ? "text" : "password"} autoComplete="off" value={target} maxLength={2000} onChange={(e) => setTarget(e.target.value)} placeholder={TARGET[kind].placeholder} required />
          </label>
          {kind !== "email" && <div className="small muted">The URL is stored encrypted and only its host is shown afterwards.</div>}
          <div className="row gap">
            <button className="btn btn-primary" type="submit" disabled={add.isPending}>
              Add channel
            </button>
          </div>
          <ErrorNote error={add.error} />
        </form>
      )}
    </section>
  );
}
