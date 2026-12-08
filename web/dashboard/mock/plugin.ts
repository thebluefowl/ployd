// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Vite plugin that mounts the mock API on the dev and preview servers. Only
// vite.config.ts loads it, and only when PLOYD_MOCK=1, so the production
// build talks to the real /api/v1.
import type { Plugin } from "vite";

import { createMockHandler } from "./server.ts";
import { MockStore } from "./store.ts";

export function ploydMockApi(opts: { stepMs?: number } = {}): Plugin {
  const handler = createMockHandler(new MockStore(opts));
  return {
    name: "ployd-mock-api",
    configureServer(server) {
      server.middlewares.use((req, res, next) => void handler(req, res, next));
    },
    configurePreviewServer(server) {
      server.middlewares.use((req, res, next) => void handler(req, res, next));
    },
  };
}
