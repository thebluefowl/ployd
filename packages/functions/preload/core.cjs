// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors

// The in-process side of @ployd/functions, as one dependency-free CommonJS
// file so ployd-build can copy it into a server image as it is (and Node
// can load it with --require before the app's own code).
//
// Everything lives on one global (Symbol.for("@ployd/functions")), so the
// copy a bundler puts into the app's chunks and the copy the preload loaded
// share one tracker: the count the pod reports is every waitUntil task of
// the process, whichever copy took it.

"use strict";

const STATE = Symbol.for("@ployd/functions");
// Read by @vercel/functions' getContext(): `globalThis[symbol]?.get?.()`.
const VERCEL_CONTEXT = Symbol.for("@vercel/request-context");

/** Default port of the pending-work listener (PLOYD_INFLIGHT_PORT). */
const DEFAULT_INFLIGHT_PORT = 9464;
const INFLIGHT_PATH = "/__ployd/inflight";
const DRAIN_PATH = "/__ployd/drain";

function state() {
  let s = globalThis[STATE];
  if (!s) {
    s = {
      pending: new Set(),
      requests: 0,
      completed: 0,
      failed: 0,
      draining: false,
      server: null,
      serverStarting: false,
      serverFailed: false,
      counting: false,
    };
    Object.defineProperty(globalThis, STATE, { value: s, enumerable: false, configurable: false, writable: false });
  }
  return s;
}

/**
 * Keeps `promise` alive in the process and counts it as pending work until
 * it settles. A rejection is logged, never thrown: the response it belongs
 * to has already been sent.
 */
function waitUntil(promise) {
  if (promise === null || typeof promise !== "object" || typeof promise.then !== "function") {
    throw new TypeError(`waitUntil can only be called with a Promise, got ${typeof promise}`);
  }
  const s = state();
  const p = Promise.resolve(promise);
  s.pending.add(p);
  p.then(
    () => {
      s.completed++;
    },
    (err) => {
      s.failed++;
      console.error("[ployd] a waitUntil task failed:", err);
    },
  ).finally(() => {
    s.pending.delete(p);
  });
}

/** What /__ployd/inflight answers. */
function counts() {
  const s = state();
  return {
    inflight: s.pending.size + s.requests,
    waitUntil: s.pending.size,
    requests: s.requests,
    completed: s.completed,
    failed: s.failed,
    draining: s.draining,
  };
}

/**
 * Makes unmodified apps that import waitUntil from @vercel/functions work:
 * that package hands the promise to whatever the global request context
 * returns. Left alone when something (Vercel itself) already set it.
 */
function installVercelContext() {
  if (globalThis[VERCEL_CONTEXT] !== undefined) return false;
  const context = { waitUntil };
  Object.defineProperty(globalThis, VERCEL_CONTEXT, {
    value: { get: () => context },
    enumerable: false,
    configurable: true,
    writable: true,
  });
  return true;
}

function inflightPort(env) {
  const v = (env.PLOYD_INFLIGHT_PORT ?? "").trim();
  if (v === "") return DEFAULT_INFLIGHT_PORT;
  if (v === "off" || v === "0") return 0;
  const n = Number(v);
  return Number.isInteger(n) && n > 0 && n < 65536 ? n : DEFAULT_INFLIGHT_PORT;
}

function isLoopback(addr) {
  return addr === "127.0.0.1" || addr === "::1" || addr === "::ffff:127.0.0.1";
}

/** The listener's request handler (exported for tests). */
function handle(req, res) {
  const s = state();
  const path = (req.url ?? "").split("?")[0];
  const send = (code, body) => {
    res.writeHead(code, { "content-type": "application/json", "cache-control": "no-store" });
    res.end(JSON.stringify(body));
  };
  if (path === INFLIGHT_PATH && (req.method === "GET" || req.method === "HEAD")) {
    return send(200, counts());
  }
  if (path === DRAIN_PATH && req.method === "POST") {
    // Only the pod itself (the preStop hook) may mark it draining.
    if (!isLoopback(req.socket.remoteAddress)) return send(403, { error: "drain is only accepted from the pod itself" });
    s.draining = true;
    return send(200, counts());
  }
  return send(404, { error: "not found" });
}

/**
 * Starts the pending-work listener on port (once per process). It never
 * keeps the process alive, and a port already taken (a second Node process
 * in the same container) is logged once and left alone.
 */
function startInflightServer(port, onListening) {
  const s = state();
  if (s.server || s.serverStarting || s.serverFailed || !port) return;
  s.serverStarting = true;
  const http = require("node:http");
  const server = http.createServer(handle);
  server.on("error", (err) => {
    s.serverStarting = false;
    s.serverFailed = true;
    s.server = null;
    console.warn(`[ployd] pending-work listener not started on port ${port}: ${err.code ?? err.message}`);
  });
  server.listen(port, () => {
    s.serverStarting = false;
    s.server = server;
    server.unref();
    if (onListening) onListening(server);
  });
}

/**
 * Counts the app's HTTP requests in progress as pending work, and starts
 * the listener on the first one: a process that never serves (npm running
 * the start script, the preStop hook's own node) never takes the port.
 */
function countRequests(port) {
  const s = state();
  if (s.counting) return;
  s.counting = true;
  const dc = require("node:diagnostics_channel");
  dc.subscribe("http.server.request.start", (msg) => {
    if (s.server && msg.server === s.server) return;
    startInflightServer(port);
    s.requests++;
    let done = false;
    msg.response.once("close", () => {
      if (!done) {
        done = true;
        s.requests--;
      }
    });
  });
}

/**
 * Installs everything the preload does: the tracker, the @vercel/functions
 * context and, unless PLOYD_INFLIGHT_PORT is "off", request counting and
 * the /__ployd/inflight listener (started with the app's first request).
 */
function install(env = process.env) {
  state();
  installVercelContext();
  const port = inflightPort(env);
  if (port) countRequests(port);
  return { port };
}

module.exports = {
  waitUntil,
  counts,
  install,
  installVercelContext,
  startInflightServer,
  handle,
  inflightPort,
  DEFAULT_INFLIGHT_PORT,
  INFLIGHT_PATH,
  DRAIN_PATH,
};
