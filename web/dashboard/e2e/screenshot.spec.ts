// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Not a test: saves a picture of the deployments page when
// PLOYD_SCREENSHOT=<file.png> is set (skipped otherwise).
import { expect, test } from "@playwright/test";

const out = process.env.PLOYD_SCREENSHOT;

test.use({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 2 });

test("deployments page screenshot", async ({ page, request }) => {
  test.skip(!out, "set PLOYD_SCREENSHOT to a .png path");
  await request.post("/__mock/reset");
  await page.goto("/api/v1/auth/github/login?redirect_to=/");
  await page.getByRole("link", { name: "Admin console" }).click();
  const rows = page.getByRole("table", { name: "Releases" }).locator("tbody tr");
  await rows.nth(1).getByRole("button", { name: "Roll back to this" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Roll back", exact: true }).click();
  await expect(rows).toHaveCount(3);
  await expect(page.getByRole("status", { name: "Auto-deploy paused" })).toBeVisible();
  await page.screenshot({ path: out!, fullPage: true });
});
