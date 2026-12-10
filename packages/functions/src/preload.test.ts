// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors

// The preload as ployd-build installs it (NODE_OPTIONS=--require ...) in a
// real Node process running an app that only imports @vercel/functions.
import { spawn, type ChildProcess } from "node:child_process";
import { createServer } from "node:net";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";
import { afterEach, expect, test } from "vitest";

const here = (p: string) => fileURLToPath(new URL(p, import.meta.url));
const require = createRequire(import.meta.url);

function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const s = createServer();
    s.listen(0, "127.0.0.1", () => {
      const port = (s.address() as { port: number }).port;
      s.close(() => resolve(port));
    });
    s.on("error", reject);
  });
}

let child: ChildProcess | undefined;
afterEach(() => {
  child?.kill("SIGKILL");
  child = undefined;
});

async function startApp(inflightPort: number): Promise<{ port: number; output: () => string }> {
  let out = "";
  child = spawn(process.execPath, [here("../testdata/app.cjs")], {
    env: {
      ...process.env,
      NODE_OPTIONS: `--require ${here("../preload/index.cjs")}`,
      PLOYD_INFLIGHT_PORT: String(inflightPort),
      VERCEL_FUNCTIONS: require.resolve("@vercel/functions"),
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  child.stdout!.on("data", (b) => (out += b));
  child.stderr!.on("data", (b) => (out += b));
  const port = await new Promise<number>((resolve, reject) => {
    const t = setTimeout(() => reject(new Error("app did not start: " + out)), 10_000);
    child!.stdout!.on("data", () => {
      const m = /listening (\d+)/.exec(out);
      if (m) {
        clearTimeout(t);
        resolve(Number(m[1]));
      }
    });
  });
  return { port, output: () => out };
}

async function counts(port: number) {
  const r = await fetch(`http://127.0.0.1:${port}/__ployd/inflight`);
  expect(r.status).toBe(200);
  return (await r.json()) as { inflight: number; waitUntil: number; requests: number; draining: boolean };
}

async function until<T>(f: () => Promise<T>, ok: (v: T) => boolean, ms = 5000): Promise<T> {
  const end = Date.now() + ms;
  for (;;) {
    try {
      const v = await f();
      if (ok(v)) return v;
    } catch (e) {
      if (Date.now() > end) throw e;
    }
    if (Date.now() > end) throw new Error("timed out");
    await new Promise((r) => setTimeout(r, 50));
  }
}

test("an unmodified @vercel/functions app reports its waitUntil work on /__ployd/inflight", async () => {
  const ip = await freePort();
  const app = await startApp(ip);
  // No request yet: the listener is not up (a process that never serves,
  // such as npm running the start script, never takes the port).
  await expect(fetch(`http://127.0.0.1:${ip}/__ployd/inflight`)).rejects.toThrow();

  const r = await fetch(`http://127.0.0.1:${app.port}/work?ms=1200`, { method: "POST" });
  expect(await r.text()).toBe("queued");
  const busy = await until(() => counts(ip), (c) => c.waitUntil === 1);
  expect(busy.inflight).toBeGreaterThanOrEqual(1);
  const idle = await until(() => counts(ip), (c) => c.inflight === 0, 5000);
  expect(idle.waitUntil).toBe(0);
  expect(app.output()).toContain("work done after 1200");
});

test("requests in progress count as pending work", async () => {
  const ip = await freePort();
  const app = await startApp(ip);
  await fetch(`http://127.0.0.1:${app.port}/`);
  const slow = fetch(`http://127.0.0.1:${app.port}/slow?ms=800`);
  const c = await until(() => counts(ip), (c) => c.requests === 1);
  expect(c.inflight).toBe(1);
  await slow;
  await until(() => counts(ip), (c) => c.inflight === 0);
});

test("drain marks the pod draining, from the pod itself only", async () => {
  const ip = await freePort();
  const app = await startApp(ip);
  await fetch(`http://127.0.0.1:${app.port}/`);
  await until(() => counts(ip), () => true);
  const r = await fetch(`http://127.0.0.1:${ip}/__ployd/drain`, { method: "POST" });
  expect(r.status).toBe(200);
  expect((await counts(ip)).draining).toBe(true);
  expect((await fetch(`http://127.0.0.1:${ip}/nope`)).status).toBe(404);
});

test("PLOYD_INFLIGHT_PORT=off: tracked, but no listener", async () => {
  const core = (await import("../preload/core.cjs")).default;
  expect(core.inflightPort({ PLOYD_INFLIGHT_PORT: "off" })).toBe(0);
  expect(core.inflightPort({})).toBe(9464);
  expect(core.inflightPort({ PLOYD_INFLIGHT_PORT: "7000" })).toBe(7000);
  expect(core.inflightPort({ PLOYD_INFLIGHT_PORT: "junk" })).toBe(9464);
});
