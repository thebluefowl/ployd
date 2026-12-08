// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// e2e against the Vite dev server with the in-memory mock API (PLOYD_MOCK=1).
// When ployd-api exists, point PLOYD_E2E_URL at a real install instead.
import { defineConfig, devices } from "@playwright/test";

const port = 5199;
const external = process.env.PLOYD_E2E_URL;

export default defineConfig({
  testDir: "e2e",
  fullyParallel: false,
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  reporter: process.env.CI ? [["list"], ["html", { open: "never" }]] : "list",
  use: {
    baseURL: external ?? `http://localhost:${port}`,
    trace: "off",
    ...devices["Desktop Chrome"],
  },
  webServer: external
    ? undefined
    : {
        command: `vite --port ${port} --strictPort`,
        env: { PLOYD_MOCK: "1", PLOYD_MOCK_STEP_MS: "80" },
        url: `http://localhost:${port}/`,
        reuseExistingServer: !process.env.CI,
        timeout: 60_000,
      },
});
