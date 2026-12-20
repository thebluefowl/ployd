// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Logs and metrics of one environment (WP-20 c). Logs: a live tail over
// SSE or a history query (time range, text filter, older pages by cursor).
// Metrics: one small SVG chart per series. Without a log or metrics source
// (observability off, or not in a cluster) the API answers 501; that is
// shown as a note, not an error.
import { useInfiniteQuery, useQueries } from "@tanstack/react-query";
import { type FormEvent, useEffect, useRef, useState } from "react";

import { api, ApiError, call, type Environment, type EnvironmentMetrics, type MetricSeries, type RuntimeLogLine } from "../api.ts";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { useEnvironments } from "../hooks.ts";
import { useRuntimeLog } from "../runtimeLog.ts";
import { useProjectContext } from "./ProjectLayout.tsx";

export const RANGES = [
  { label: "Last 15 minutes", seconds: 900 },
  { label: "Last hour", seconds: 3600 },
  { label: "Last 6 hours", seconds: 21_600 },
  { label: "Last 24 hours", seconds: 86_400 },
  { label: "Last 7 days", seconds: 604_800 },
];

export const isUnavailable = (e: unknown) => e instanceof ApiError && e.status === 501;

const envLabel = (e: Environment) => (e.kind === "production" ? "Production" : `Preview ${e.ref.branch ?? `#${e.ref.pullRequest}`}`);

/** The environment the page is about: production unless another is picked. */
export function useEnvChoice(projectId: string) {
  const envs = useEnvironments(projectId);
  const [picked, setPicked] = useState("");
  const items = (envs.data?.items ?? []).filter((e) => e.state !== "deleted");
  const env = items.find((e) => e.id === picked) ?? items.find((e) => e.kind === "production") ?? items[0];
  const picker = (
    <label className="row gap">
      Environment
      <select value={env?.id ?? ""} onChange={(e) => setPicked(e.target.value)}>
        {items.map((e) => (
          <option key={e.id} value={e.id}>
            {envLabel(e)}
          </option>
        ))}
      </select>
    </label>
  );
  return { env, picker, loading: envs.isPending, error: envs.error };
}

export function UnavailableNote({ what }: { what: string }) {
  return (
    <div className="note note-info" role="status">
      {what} are not available here: this install has no source for them (observability is off, or Ployd is not running in a cluster).
    </div>
  );
}

type LogPage = { items: RuntimeLogLine[]; nextCursor?: string };

function LogRows({ lines }: { lines: { key: string | number; l: RuntimeLogLine }[] }) {
  return lines.map(({ key, l }) => (
    <div key={key} className={`log-line log-${l.stream ?? "stdout"}`}>
      <span className="log-step" title={l.at}>
        {l.at.slice(11, 19)}
      </span>
      <span className="log-text">
        {l.pod && <span className="muted">{l.pod} </span>}
        {l.text}
      </span>
    </div>
  ));
}

export function Logs() {
  const p = useProjectContext();
  const { env, picker, loading, error } = useEnvChoice(p.id);
  const [mode, setMode] = useState<"live" | "history">("live");
  const [paused, setPaused] = useState(false);
  const [q, setQ] = useState("");
  const [range, setRange] = useState(3600);
  // What the history query runs with; the time is fixed so older pages line up.
  const [applied, setApplied] = useState({ q: "", range: 3600, at: Date.now() });
  const envId = env?.id ?? "";
  const history = useInfiniteQuery({
    queryKey: ["runtime-logs", envId, applied],
    enabled: !!envId,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam }) =>
      call<LogPage>(
        api.GET("/environments/{environment}/logs", {
          params: {
            path: { environment: envId },
            query: { start: new Date(applied.at - applied.range * 1000).toISOString(), end: new Date(applied.at).toISOString(), ...(applied.q ? { q: applied.q } : {}), ...(pageParam ? { cursor: pageParam } : {}), limit: 200 },
          },
        }),
      ),
    getNextPageParam: (last) => last.nextCursor,
    retry: (n, e) => !isUnavailable(e) && n < 2,
  });
  const unavailable = isUnavailable(history.error);
  const live = useRuntimeLog(envId, { q: applied.q, paused, enabled: mode === "live" && !unavailable && !history.isPending });
  const bottom = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!paused) bottom.current?.scrollIntoView?.({ block: "nearest" });
  }, [live.lines.length, paused]);
  const search = (e: FormEvent) => {
    e.preventDefault();
    setApplied({ q: q.trim(), range, at: Date.now() });
  };
  if (loading) return <Loading />;
  if (error) return <ErrorNote error={error} />;
  // History is newest first; show oldest first like the tail.
  const rows = (history.data?.pages ?? []).flatMap((pg) => pg.items).reverse();
  return (
    <div className="stack">
      <form className="row gap" aria-label="Log filters" onSubmit={search}>
        {picker}
        <div className="segmented" role="group" aria-label="Mode">
          <button type="button" className={mode === "live" ? "on" : ""} aria-pressed={mode === "live"} onClick={() => setMode("live")}>
            Live
          </button>
          <button type="button" className={mode === "history" ? "on" : ""} aria-pressed={mode === "history"} onClick={() => setMode("history")}>
            History
          </button>
        </div>
        <label className="row gap">
          Filter
          <input value={q} maxLength={200} onChange={(e) => setQ(e.target.value)} placeholder="text in the line" />
        </label>
        {mode === "history" && (
          <label className="row gap">
            Range
            <select value={range} onChange={(e) => setRange(Number(e.target.value))}>
              {RANGES.map((r) => (
                <option key={r.seconds} value={r.seconds}>
                  {r.label}
                </option>
              ))}
            </select>
          </label>
        )}
        <button className="btn" type="submit">
          {mode === "live" ? "Apply" : "Search"}
        </button>
        <span className="spacer" />
        {mode === "live" && !unavailable && (
          <button className="btn" type="button" onClick={() => setPaused(!paused)}>
            {paused ? "Resume" : "Pause"}
          </button>
        )}
      </form>
      {unavailable ? (
        <UnavailableNote what="Runtime logs" />
      ) : mode === "live" ? (
        <section className="log" aria-label="Live log" data-testid="live-log">
          {live.lines.length === 0 && <div className="log-line muted">{paused ? "Paused." : "Waiting for output…"}</div>}
          {live.hidden > 0 && <div className="log-line muted">{live.hidden} earlier lines hidden.</div>}
          <LogRows lines={live.lines.map((l) => ({ key: l.id, l }))} />
          {live.error && <div className="log-line log-stderr">{live.error}</div>}
          <div ref={bottom} />
        </section>
      ) : history.isPending ? (
        <Loading />
      ) : history.error ? (
        <ErrorNote error={history.error} />
      ) : (
        <>
          {history.hasNextPage && (
            <button className="btn" disabled={history.isFetchingNextPage} onClick={() => void history.fetchNextPage()}>
              Load older
            </button>
          )}
          <section className="log" aria-label="Log history" data-testid="history-log">
            {rows.length === 0 && <div className="log-line muted">No lines in this range.</div>}
            <LogRows lines={rows.map((l, i) => ({ key: i, l }))} />
          </section>
        </>
      )}
    </div>
  );
}

const fmt: Record<MetricSeries, (v: number) => string> = {
  requests: (v) => `${v.toFixed(2)} req/s`,
  errors: (v) => `${v.toFixed(2)} err/s`,
  error_rate: (v) => `${(v * 100).toFixed(1)}%`,
  latency_p50: (v) => `${Math.round(v * 1000)} ms`,
  latency_p95: (v) => `${Math.round(v * 1000)} ms`,
  cpu: (v) => `${v.toFixed(3)} cores`,
  memory: (v) => `${Math.round(v / 2 ** 20)} MiB`,
};
export const formatValue = (s: MetricSeries, v: number) => fmt[s](v);

// Readable on the dark theme (styles.css --accent and --bad).
const COLORS = ["#6ea8ff", "#ff6b61"];
const W = 480;
const H = 120;

/** Lines of one or more series on a shared 0..max scale. */
export function LineChart({ title, lines }: { title: string; lines: { series: MetricSeries; points: EnvironmentMetrics["points"] }[] }) {
  const all = lines.flatMap((l) => l.points);
  const t0 = Math.min(...all.map((p) => Date.parse(p.at)));
  const t1 = Math.max(...all.map((p) => Date.parse(p.at)));
  const max = Math.max(...all.map((p) => p.value), 0) || 1;
  const x = (at: string) => (t1 === t0 ? W / 2 : ((Date.parse(at) - t0) / (t1 - t0)) * W);
  const y = (v: number) => H - (v / max) * (H - 4) - 2;
  return (
    <svg viewBox={`0 0 ${W} ${H}`} width="100%" height={H} role="img" aria-label={`${title}: ${lines.map((l) => `${l.series} now ${l.points.length ? formatValue(l.series, l.points[l.points.length - 1]!.value) : "no data"}`).join(", ")}; maximum ${formatValue(lines[0]!.series, max)}`}>
      <line x1="0" y1={H - 1} x2={W} y2={H - 1} stroke="rgba(255, 255, 255, 0.14)" />
      {lines.map((l, i) => (
        <polyline key={l.series} fill="none" stroke={COLORS[i % COLORS.length]} strokeWidth="1.5" points={l.points.map((p) => `${x(p.at).toFixed(1)},${y(p.value).toFixed(1)}`).join(" ")} />
      ))}
    </svg>
  );
}

export const CARDS: { title: string; series: MetricSeries[] }[] = [
  { title: "Requests", series: ["requests"] },
  { title: "Errors", series: ["errors"] },
  { title: "Error rate", series: ["error_rate"] },
  { title: "Latency", series: ["latency_p50", "latency_p95"] },
  { title: "CPU", series: ["cpu"] },
  { title: "Memory", series: ["memory"] },
];

export function MetricCard({ envId, title, series, seconds }: { envId: string; title: string; series: MetricSeries[]; seconds: number }) {
  const results = useQueries({
    queries: series.map((s) => ({
      queryKey: ["metrics", envId, s, seconds],
      queryFn: () => {
        const end = new Date();
        return call<EnvironmentMetrics>(
          api.GET("/environments/{environment}/metrics", { params: { path: { environment: envId }, query: { series: s, start: new Date(end.getTime() - seconds * 1000).toISOString(), end: end.toISOString() } } }),
        );
      },
      retry: (n: number, e: unknown) => !isUnavailable(e) && n < 2,
      refetchInterval: 30_000,
    })),
  });
  const pending = results.some((r) => r.isPending);
  const failed = results.find((r) => r.error && !isUnavailable(r.error));
  const ok = results.flatMap((r, i) => (r.data ? [{ series: series[i]!, m: r.data }] : []));
  const current = ok.length > 0 && ok.every((o) => o.m.current);
  return (
    <section className="card" aria-label={title}>
      <div className="card-head">
        <h2>{title}</h2>
        {ok.map((o, i) => (
          <span key={o.series} className="small mono" style={{ color: COLORS[i % COLORS.length] }}>
            {series.length > 1 ? `${o.series} ` : ""}
            {o.m.points.length ? formatValue(o.series, o.m.points[o.m.points.length - 1]!.value) : "no data"}
          </span>
        ))}
      </div>
      <div className="pad">
        {pending ? (
          <Loading />
        ) : failed ? (
          <ErrorNote error={failed.error} />
        ) : ok.length === 0 ? (
          <div className="muted small" role="status" data-unavailable>
            Not available without Prometheus (turn observability on to chart this).
          </div>
        ) : current ? (
          <div className="muted small">Current value only: no history without Prometheus.</div>
        ) : ok.every((o) => o.m.points.length === 0) ? (
          <div className="muted small">No data in this range.</div>
        ) : (
          <LineChart title={title} lines={ok.map((o) => ({ series: o.series, points: o.m.points }))} />
        )}
      </div>
    </section>
  );
}

export function Metrics() {
  const p = useProjectContext();
  const { env, picker, loading, error } = useEnvChoice(p.id);
  const [seconds, setSeconds] = useState(3600);
  if (loading) return <Loading />;
  if (error) return <ErrorNote error={error} />;
  return (
    <div className="stack">
      <div className="row gap">
        {picker}
        <label className="row gap">
          Range
          <select value={seconds} onChange={(e) => setSeconds(Number(e.target.value))}>
            {RANGES.map((r) => (
              <option key={r.seconds} value={r.seconds}>
                {r.label}
              </option>
            ))}
          </select>
        </label>
      </div>
      <div className="muted small">Requests, errors and latency come from ployd-edge, so they cover static sites, previews and protected apps. CPU and memory come from the environment's pods.</div>
      {env ? CARDS.map((c) => <MetricCard key={c.title} envId={env.id} seconds={seconds} {...c} />) : <div className="pad muted">No environment yet.</div>}
    </div>
  );
}
