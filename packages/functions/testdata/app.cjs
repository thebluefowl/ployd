// SPDX-License-Identifier: MIT
// Copyright (c) 2026 The Ployd Authors

// An unmodified app (it knows nothing about Ployd) for preload.test.ts:
// POST /work?ms=N hands N ms of work to @vercel/functions' waitUntil and
// answers at once. Started with --require preload/index.cjs.
"use strict";
const http = require("node:http");
const { waitUntil } = require(process.env.VERCEL_FUNCTIONS);

const server = http.createServer((req, res) => {
  const u = new URL(req.url, "http://x");
  if (u.pathname === "/work") {
    const ms = Number(u.searchParams.get("ms") ?? "0");
    waitUntil(new Promise((r) => setTimeout(() => {
      console.log(`work done after ${ms}`);
      r();
    }, ms)));
    res.end("queued");
    return;
  }
  if (u.pathname === "/slow") {
    setTimeout(() => res.end("slow"), Number(u.searchParams.get("ms") ?? "0"));
    return;
  }
  res.end("ok");
});
server.listen(0, "127.0.0.1", () => console.log(`listening ${server.address().port}`));
