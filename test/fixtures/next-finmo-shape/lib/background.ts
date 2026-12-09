// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Work handed to waitUntil: it runs on after the response (40 to 60 s in
// the app this fixture is shaped like). The counters let a test see whether
// a pod drained its pending work before it stopped.
let pending = 0;
let completed = 0;

export const DEFAULT_DELAY_MS = 45_000;
const MAX_DELAY_MS = 60_000;

export function delayFrom(body: string): number {
  try {
    const v = JSON.parse(body)?.delayMs;
    if (typeof v === "number" && v >= 0) return Math.min(v, MAX_DELAY_MS);
  } catch {
    // not JSON: the default delay
  }
  return DEFAULT_DELAY_MS;
}

export function backgroundWork(kind: string, delayMs: number): Promise<void> {
  pending++;
  return new Promise<void>((resolve) => {
    setTimeout(() => {
      pending--;
      completed++;
      console.log(`[background] ${kind} finished after ${delayMs} ms`);
      resolve();
    }, delayMs);
  });
}

export function backgroundCounts() {
  return { pending, completed };
}
