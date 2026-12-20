// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { RuntimeLogLine } from "./api.ts";
import type { EventSourceLike } from "./logStream.ts";
import { isReplay, MAX_RECONNECTS, useRuntimeLog } from "./runtimeLog.ts";

const line = (n: number, text = `line ${n}`): RuntimeLogLine => ({ at: `2026-12-08T10:00:${String(n).padStart(2, "0")}Z`, pod: "web-1", stream: "stdout", text });

class Fake implements EventSourceLike {
  static all: Fake[] = [];
  listeners: Record<string, ((ev: MessageEvent<string>) => void)[]> = {};
  onerror: ((ev: Event) => void) | null = null;
  readyState = 1;
  url: string;
  constructor(url: string) {
    this.url = url;
    Fake.all.push(this);
  }
  addEventListener(type: string, fn: (ev: MessageEvent<string>) => void) {
    (this.listeners[type] ??= []).push(fn);
  }
  emit(l: RuntimeLogLine) {
    for (const fn of this.listeners.log ?? []) fn(new MessageEvent("log", { data: JSON.stringify(l) }));
  }
  drop() {
    this.readyState = 2;
    this.onerror?.(new Event("error"));
  }
  close() {
    this.readyState = 2;
  }
}
const open = (url: string) => new Fake(url);
const last = () => Fake.all[Fake.all.length - 1]!;

beforeEach(() => {
  Fake.all = [];
  vi.useFakeTimers();
});
afterEach(() => vi.useRealTimers());

describe("isReplay", () => {
  it("matches only the same line at the same instant", () => {
    expect(isReplay([line(1), line(2)], line(2))).toBe(true);
    expect(isReplay([line(1), line(2)], line(2, "other"))).toBe(false);
    expect(isReplay([line(1), line(2)], line(3))).toBe(false);
  });
});

describe("useRuntimeLog", () => {
  it("opens the stream with the filter and collects lines", () => {
    const { result } = renderHook(() => useRuntimeLog("env_1", { q: "boom" }, open));
    expect(last().url).toBe("/api/v1/environments/env_1/logs/stream?q=boom");
    act(() => (last().emit(line(1)), last().emit(line(2))));
    expect(result.current.lines.map((l) => l.text)).toEqual(["line 1", "line 2"]);
  });

  it("reopens a closed stream from the last line and drops the replay", () => {
    const { result } = renderHook(() => useRuntimeLog("env_1", {}, open));
    act(() => (last().emit(line(1)), last().emit(line(2))));
    act(() => last().drop());
    expect(Fake.all).toHaveLength(1); // waits before retrying
    act(() => vi.advanceTimersByTime(1000));
    expect(Fake.all).toHaveLength(2);
    expect(last().url).toBe("/api/v1/environments/env_1/logs/stream?since=2026-12-08T10%3A00%3A02Z");
    act(() => (last().emit(line(2)), last().emit(line(3))));
    expect(result.current.lines.map((l) => l.text)).toEqual(["line 1", "line 2", "line 3"]);
  });

  it("gives up after repeated failures and reports it", () => {
    const { result } = renderHook(() => useRuntimeLog("env_1", {}, open));
    for (let i = 0; i <= MAX_RECONNECTS; i++) {
      act(() => last().drop());
      act(() => vi.advanceTimersByTime(20_000));
    }
    expect(Fake.all).toHaveLength(MAX_RECONNECTS + 1);
    expect(result.current.error).toMatch(/closed/);
  });

  it("closes while paused and resumes after the last line", () => {
    const { result, rerender } = renderHook(({ paused }) => useRuntimeLog("env_1", { paused }, open), { initialProps: { paused: false } });
    act(() => last().emit(line(1)));
    const first = last();
    rerender({ paused: true });
    expect(first.readyState).toBe(2);
    rerender({ paused: false });
    expect(last()).not.toBe(first);
    expect(last().url).toContain("since=2026-12-08T10%3A00%3A01Z");
    expect(result.current.lines).toHaveLength(1);
  });
});
