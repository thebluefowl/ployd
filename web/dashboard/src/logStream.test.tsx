// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { act, renderHook } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import type { LogLine } from "./api.ts";
import { addToState, appendLine, type EventSourceLike, type LogState, MAX_LINES, useBuildLog } from "./logStream.ts";

const line = (seq: number): LogLine => ({ seq, at: "2026-12-08T10:00:00Z", stream: "stdout", text: `line ${seq}` });

class FakeSource implements EventSourceLike {
  static last: FakeSource;
  url: string;
  listeners: Record<string, ((ev: MessageEvent<string>) => void)[]> = {};
  onerror: ((ev: Event) => void) | null = null;
  readyState = 1;
  closed = false;
  constructor(url: string) {
    this.url = url;
    FakeSource.last = this;
  }
  addEventListener(type: string, fn: (ev: MessageEvent<string>) => void) {
    (this.listeners[type] ??= []).push(fn);
  }
  emit(type: string, data: unknown) {
    for (const fn of this.listeners[type] ?? []) fn(new MessageEvent(type, { data: JSON.stringify(data) }));
  }
  close() {
    this.closed = true;
    this.readyState = 2;
  }
}
const open = (url: string) => new FakeSource(url);

describe("appendLine", () => {
  it("keeps order and drops repeats after a reconnect", () => {
    let lines = [line(1), line(2)];
    lines = appendLine(lines, line(2));
    lines = appendLine(lines, line(3));
    lines = appendLine(lines, line(1));
    expect(lines.map((l) => l.seq)).toEqual([1, 2, 3]);
  });
});

describe("useBuildLog", () => {
  it("collects log events until end, then closes the stream", () => {
    const { result } = renderHook(() => useBuildLog("bld_1", open));
    const src = FakeSource.last;
    expect(src.url).toBe("/api/v1/builds/bld_1/logs");
    act(() => {
      src.emit("log", line(1));
      src.emit("log", line(2));
    });
    expect(result.current.lines.map((l) => l.text)).toEqual(["line 1", "line 2"]);
    expect(result.current.ended).toBeUndefined();
    act(() => src.emit("end", { status: "succeeded" }));
    expect(result.current.ended).toBe("succeeded");
    expect(src.closed).toBe(true);
  });

  it("reports a stream the browser gave up on", () => {
    const { result } = renderHook(() => useBuildLog("bld_2", open));
    const src = FakeSource.last;
    act(() => {
      src.readyState = 2;
      src.onerror?.(new Event("error"));
    });
    expect(result.current.error).toMatch(/closed/);
  });
});

describe("addToState", () => {
  it("keeps the last MAX_LINES lines and counts the rest", () => {
    let s: LogState = { lines: [], hidden: 0 };
    for (let i = 1; i <= MAX_LINES + 3; i++) s = addToState(s, line(i));
    expect(s.lines).toHaveLength(MAX_LINES);
    expect(s.lines[0]!.seq).toBe(4);
    expect(s.hidden).toBe(3);
    expect(addToState(s, line(1))).toBe(s);
  });
});
