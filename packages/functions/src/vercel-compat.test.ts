// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors

// The real @vercel/functions package against the global request context
// the preload installs (its own file: vitest gives each file a fresh
// process, so the context is not there before install()).
import { expect, test } from "vitest";
import { waitUntil as vercelWaitUntil } from "@vercel/functions";

import core from "../preload/core.cjs";

// What @vercel/functions' getContext() reads (get-context.js).
const SYMBOL = Symbol.for("@vercel/request-context");
type Ctx = { get?: () => { waitUntil?: (p: Promise<unknown>) => void } };
const getContext = () => (globalThis as unknown as Record<symbol, Ctx | undefined>)[SYMBOL]?.get?.() ?? {};

test("without the preload, @vercel/functions' waitUntil goes nowhere", () => {
  expect(getContext()).toEqual({});
  const before = core.counts().waitUntil;
  vercelWaitUntil(new Promise(() => {}));
  expect(core.counts().waitUntil).toBe(before);
});

test("with the context installed, @vercel/functions' waitUntil is tracked", async () => {
  expect(core.installVercelContext()).toBe(true);
  expect(typeof getContext().waitUntil).toBe("function");
  let resolve!: () => void;
  const p = new Promise<void>((r) => (resolve = r));
  const before = core.counts().waitUntil;
  vercelWaitUntil(p);
  expect(core.counts().waitUntil).toBe(before + 1);
  resolve();
  await new Promise((r) => setTimeout(r, 0));
  expect(core.counts().waitUntil).toBe(before);
});

test("a context someone else set (Vercel itself) is left alone", () => {
  expect(core.installVercelContext()).toBe(false);
});
