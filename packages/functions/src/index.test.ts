// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors
import { afterEach, describe, expect, test, vi } from "vitest";
import * as vercel from "@vercel/functions";

import { geolocation, inflight, ipAddress, waitUntil } from "./index.ts";

function deferred() {
  let resolve!: () => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<void>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const tick = () => new Promise((r) => setTimeout(r, 0));

describe("waitUntil tracker", () => {
  afterEach(() => vi.restoreAllMocks());

  test("counts a promise as pending until it settles", async () => {
    const before = inflight();
    const d = deferred();
    waitUntil(d.promise);
    expect(inflight().waitUntil).toBe(before.waitUntil + 1);
    expect(inflight().inflight).toBe(before.inflight + 1);
    d.resolve();
    await tick();
    expect(inflight().waitUntil).toBe(before.waitUntil);
    expect(inflight().completed).toBe(before.completed + 1);
  });

  test("a rejected task is logged and counted, never thrown", async () => {
    const err = vi.spyOn(console, "error").mockImplementation(() => {});
    const before = inflight();
    const d = deferred();
    waitUntil(d.promise);
    d.reject(new Error("boom"));
    await tick();
    await tick();
    expect(inflight().waitUntil).toBe(before.waitUntil);
    expect(inflight().failed).toBe(before.failed + 1);
    expect(err).toHaveBeenCalled();
  });

  test("refuses what is not a promise, as @vercel/functions does", () => {
    expect(() => waitUntil(42 as unknown as Promise<void>)).toThrow(TypeError);
    expect(() => vercel.waitUntil(42 as unknown as Promise<void>)).toThrow(TypeError);
  });

  test("many tasks at once", async () => {
    const before = inflight().waitUntil;
    const ds = Array.from({ length: 50 }, deferred);
    ds.forEach((d) => waitUntil(d.promise));
    expect(inflight().waitUntil).toBe(before + 50);
    ds.forEach((d) => d.resolve());
    await tick();
    expect(inflight().waitUntil).toBe(before);
  });
});

describe("ipAddress and geolocation", () => {
  test("ipAddress is the entry the Gateway appended", () => {
    const req = new Request("http://x/", { headers: { "x-forwarded-for": "6.6.6.6, 203.0.113.9" } });
    expect(ipAddress(req)).toBe("203.0.113.9");
    expect(ipAddress(req.headers)).toBe("203.0.113.9");
    expect(ipAddress(new Request("http://x/"))).toBeUndefined();
  });

  test("geolocation reads ployd-edge's country, same shape as @vercel/functions", () => {
    const req = new Request("http://x/", { headers: { "x-ployd-ip-country": "sg" } });
    const geo = geolocation(req);
    expect(geo.country).toBe("SG");
    expect(geo.flag).toBe("🇸🇬");
    // Every key we return is one @vercel/functions' Geo has.
    const vercelKeys = Object.keys(vercel.geolocation(new Request("http://x/")));
    for (const k of Object.keys(geo)) expect(vercelKeys).toContain(k);
  });

  test("no database at the edge: no geo", () => {
    expect(geolocation(new Request("http://x/"))).toEqual({ country: undefined, flag: undefined });
  });
});
