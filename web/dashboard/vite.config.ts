// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { fileURLToPath } from "node:url";

import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

import { ploydMockApi } from "./mock/plugin.ts";

// PLOYD_MOCK=1 serves /api/v1 from the in-memory mock (dev and preview
// servers only). Without it, /api/v1 goes to PLOYD_API (default: the API on
// localhost:8080) in dev, and to the same origin in production, where the
// Go API server serves this SPA.
const mock = process.env.PLOYD_MOCK === "1";

export default defineConfig({
  // The workspace client from source, so no build of it is needed first.
  resolve: { alias: { "@ployd/api-client": fileURLToPath(new URL("../api-client/src/index.ts", import.meta.url)) } },
  plugins: [react(), ...(mock ? [ploydMockApi({ stepMs: Number(process.env.PLOYD_MOCK_STEP_MS ?? 120) })] : [])],
  server: mock ? {} : { proxy: { "/api": { target: process.env.PLOYD_API ?? "http://localhost:8080", changeOrigin: false } } },
  build: { outDir: "dist", sourcemap: true },
  test: {
    environment: "jsdom",
    include: ["src/**/*.test.{ts,tsx}", "mock/**/*.test.ts"],
    setupFiles: ["src/test/setup.ts"],
  },
});
