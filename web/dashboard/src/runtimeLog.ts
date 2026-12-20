// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The live tail of an environment's runtime logs (GET
// /environments/{environment}/logs/stream, server-sent events). While the
// browser retries by itself, EventSource resends Last-Event-ID. When it gives
// up (readyState CLOSED) the hook reopens the stream itself with `since` set
// to the last line's time (a header cannot be set on an EventSource), and
// drops the replayed lines. Pausing closes the stream; resuming picks up
// from the last line.
import { useEffect, useRef, useState } from "react";

import { type RuntimeLogLine, runtimeLogsStreamUrl } from "./api.ts";
import { type EventSourceLike, MAX_LINES, type OpenStream } from "./logStream.ts";

export const defaultOpen: OpenStream = (url) => new EventSource(url, { withCredentials: true }) as unknown as EventSourceLike;

export const MAX_RECONNECTS = 5;
const reconnectDelay = (attempt: number) => Math.min(1000 * 2 ** attempt, 15_000);

export interface RuntimeLine extends RuntimeLogLine {
  /** Local, increasing: the React key. */
  id: number;
}

export interface RuntimeLogState {
  lines: RuntimeLine[];
  hidden: number;
  /** Set once reconnecting gave up; reload or resume to try again. */
  error?: string;
}

/** Whether `line` repeats one already held at the same instant (a replay after reconnecting). */
export function isReplay(lines: readonly RuntimeLogLine[], line: RuntimeLogLine): boolean {
  for (let i = lines.length - 1; i >= 0 && lines[i]!.at >= line.at; i--) {
    const l = lines[i]!;
    if (l.at === line.at && l.pod === line.pod && l.text === line.text) return true;
  }
  return false;
}

export function useRuntimeLog(environmentId: string, opts: { q?: string; paused?: boolean; enabled?: boolean } = {}, open: OpenStream = defaultOpen) {
  const { q = "", paused = false, enabled = true } = opts;
  const [state, setState] = useState<RuntimeLogState>({ lines: [], hidden: 0 });
  const last = useRef<string | undefined>(undefined);
  const nextId = useRef(0);

  useEffect(() => {
    last.current = undefined;
    setState({ lines: [], hidden: 0 });
  }, [environmentId, q]);

  useEffect(() => {
    if (paused || !enabled || !environmentId) return;
    let es: ReturnType<OpenStream> | undefined;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let attempt = 0;
    let stopped = false;
    const connect = () => {
      es = open(runtimeLogsStreamUrl(environmentId, last.current, q));
      es.addEventListener("log", (ev) => {
        attempt = 0;
        const line = JSON.parse(ev.data) as RuntimeLogLine;
        setState((s) => {
          if (isReplay(s.lines, line)) return s;
          const lines = [...s.lines, { ...line, id: nextId.current++ }];
          const over = Math.max(0, lines.length - MAX_LINES);
          return { lines: over ? lines.slice(over) : lines, hidden: s.hidden + over };
        });
        last.current = line.at;
      });
      es.onerror = () => {
        // CONNECTING (0): the browser is retrying with Last-Event-ID. CLOSED (2): it gave up.
        if (stopped || es!.readyState !== 2) return;
        es!.close();
        if (attempt >= MAX_RECONNECTS) return setState((s) => ({ ...s, error: "The log stream closed. Resume to try again." }));
        timer = setTimeout(connect, reconnectDelay(attempt++));
      };
    };
    setState((s) => (s.error ? { ...s, error: undefined } : s));
    connect();
    return () => {
      stopped = true;
      clearTimeout(timer);
      es?.close();
    };
  }, [environmentId, q, paused, enabled, open]);
  return state;
}
