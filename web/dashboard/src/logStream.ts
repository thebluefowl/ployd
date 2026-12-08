// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The build log stream (GET /builds/{build}/logs, server-sent events): `log`
// events carry a LogLine with its seq as the event id, then one `end` event
// with the build's final status. EventSource resends Last-Event-ID itself
// when it reconnects; lines are still de-duplicated by seq.
import { useEffect, useState } from "react";

import { buildLogsUrl, type LogLine } from "./api.ts";

export interface EventSourceLike {
  addEventListener(type: string, fn: (ev: MessageEvent<string>) => void): void;
  onerror: ((ev: Event) => void) | null;
  readyState: number;
  close(): void;
}

export type OpenStream = (url: string) => EventSourceLike;

const defaultOpen: OpenStream = (url) => new EventSource(url, { withCredentials: true }) as unknown as EventSourceLike;

export interface LogState {
  lines: LogLine[];
  /** Final build status, once the `end` event arrived. */
  ended?: string;
  error?: string;
}

/** Adds a line, keeping seq order and dropping repeats. */
export function appendLine(lines: LogLine[], line: LogLine): LogLine[] {
  const last = lines[lines.length - 1];
  if (!last || line.seq > last.seq) return [...lines, line];
  if (lines.some((l) => l.seq === line.seq)) return lines;
  return [...lines, line].sort((a, b) => a.seq - b.seq);
}

export function useBuildLog(buildId: string, open: OpenStream = defaultOpen): LogState {
  const [state, setState] = useState<LogState>({ lines: [] });
  useEffect(() => {
    setState({ lines: [] });
    const es = open(buildLogsUrl(buildId));
    es.addEventListener("log", (ev) => {
      const line = JSON.parse(ev.data) as LogLine;
      setState((s) => ({ ...s, lines: appendLine(s.lines, line) }));
    });
    es.addEventListener("end", (ev) => {
      const { status } = JSON.parse(ev.data) as { status: string };
      setState((s) => ({ ...s, ended: status, error: undefined }));
      es.close();
    });
    es.onerror = () => {
      // CONNECTING (0) means the browser is retrying; CLOSED (2) means it gave up.
      if (es.readyState === 2) setState((s) => ({ ...s, error: "The log stream closed. Reload to try again." }));
    };
    return () => es.close();
  }, [buildId, open]);
  return state;
}
