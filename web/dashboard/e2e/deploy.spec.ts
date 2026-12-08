// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// WP-09 acceptance: connect a repo, deploy, see the live URL, roll back.
import { expect, test } from "@playwright/test";

test.beforeEach(async ({ request }) => {
  await request.post("/__mock/reset");
});

test("connect repo, deploy, see the live URL, roll back", async ({ page }) => {
  // Login
  await page.goto("/");
  await expect(page).toHaveURL(/\/login/);
  await page.getByRole("link", { name: "Continue with GitHub" }).click();
  await expect(page.getByRole("heading", { name: "Projects" })).toBeVisible();
  await expect(page.getByRole("link", { name: "Admin console" })).toBeVisible();

  // Connect repo: pick it in the GitHub repo picker and create the project.
  await page.getByRole("link", { name: "New project" }).click();
  await page.getByLabel("Search repositories").fill("market");
  await page.getByRole("button", { name: "Import acme/marketing-site" }).click();
  await expect(page.getByText("https://marketing-site.apps.example.com")).toBeVisible();
  await page.getByRole("button", { name: "Create and deploy" }).click();

  // The first build runs; open its log and watch it stream over SSE.
  await expect(page.getByRole("heading", { name: "marketing-site" })).toBeVisible();
  await page.getByRole("link", { name: /^Build / }).first().click();
  const log = page.getByTestId("build-log");
  await expect(log).toContainText("Cloning acme/marketing-site");
  await expect(log).toContainText("vite v8.4.2 building for production");
  await expect(log).toContainText("Build succeeded.");

  // Live URL shown.
  await expect(page.getByTestId("live-url")).toHaveText("https://marketing-site.apps.example.com");

  // Deploy again from the Deployments page (redeploy), so there is something to roll back to.
  await page.getByRole("link", { name: "← Deployments" }).click();
  await page.getByRole("button", { name: "Deploy main" }).click();
  await expect(page.getByTestId("build-log")).toContainText("Build succeeded.");
  await page.getByRole("link", { name: "← Deployments" }).click();

  const releases = page.getByRole("table", { name: "Releases" }).locator("tbody tr");
  await expect(releases).toHaveCount(2);
  await expect(page.getByTestId("live-url")).toHaveText("https://marketing-site.apps.example.com");
  const first = releases.nth(1);
  const firstId = await first.getAttribute("data-release");
  await expect(releases.nth(0)).toContainText("current");

  // Roll back: the dialog says env values stay and auto-deploy pauses.
  await first.getByRole("button", { name: "Roll back to this" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toContainText("Environment variables keep their current values");
  await expect(dialog).toContainText("Auto-deploy will be paused");
  await dialog.getByRole("button", { name: "Roll back", exact: true }).click();
  await expect(dialog).toBeHidden();

  // The new current release is a rollback to the first one.
  await expect(releases).toHaveCount(3);
  await expect(releases.nth(0)).toContainText("current");
  await expect(releases.nth(0)).toContainText(`rollback to ${firstId!.slice(-6)}`);
  await expect(page.getByTestId("current-release")).toContainText("rollback");

  // Auto-deploy is paused, and can be resumed.
  const paused = page.getByRole("status", { name: "Auto-deploy paused" });
  await expect(paused).toBeVisible();
  await page.getByRole("button", { name: "Resume auto-deploy" }).click();
  await expect(paused).toBeHidden();
});

test("env vars: add a build variable scoped to preview", async ({ page }) => {
  await page.goto("/api/v1/auth/github/login?redirect_to=/");
  await page.getByRole("link", { name: "Admin console" }).click();
  await page.getByRole("link", { name: "Environment variables" }).click();
  await expect(page.getByRole("table", { name: "Environment variables" })).toContainText("SENTRY_DSN");
  await page.getByRole("button", { name: "Preview" }).click();
  await page.getByLabel("Key").fill("VITE_FLAG");
  await page.getByLabel("Value").fill("on");
  await page.getByRole("radio", { name: /^Build/ }).check();
  await page.getByRole("button", { name: "Add variable" }).click();
  const row = page.locator('tr[data-key="VITE_FLAG"]');
  await expect(row).toContainText("Build");
  await expect(row).toContainText("reaches browser");
  await expect(page.getByRole("status")).toContainText("redeploy");
});

test("settings: routing and caching are read-only from ployd.toml", async ({ page }) => {
  await page.goto("/api/v1/auth/github/login?redirect_to=/");
  await page.getByRole("link", { name: "Admin console" }).click();
  await page.getByRole("link", { name: "Settings" }).click();
  const routing = page.getByRole("region", { name: "Routing" });
  await expect(routing).toContainText("Defined in ployd.toml");
  await expect(routing).toContainText("https://api.acme.com/:splat");
  const caching = page.getByRole("region", { name: "Caching and headers" });
  await expect(caching).toContainText("public, max-age=31536000, immutable");
  await expect(page.getByText("admin-console-pr-42.apps.example.com")).toBeVisible();
  // Nested option: the branch field appears inside "One branch".
  await page.getByRole("radio", { name: /One branch/ }).check();
  await page.getByLabel("Branch", { exact: true }).fill("staging");
  await page.getByRole("button", { name: "Save settings" }).click();
  await expect(page.getByText("Saved.")).toBeVisible();
});

test("RBAC: actions are hidden without the permission", async ({ page, request }) => {
  await request.put("/__mock/grants", { data: [{ permission: "project.read" }, { permission: "deploy", scopes: ["preview"] }, { permission: "env.write", scopes: ["preview"] }] });
  await page.goto("/api/v1/auth/github/login?redirect_to=/");
  await expect(page.getByRole("link", { name: "New project" })).toHaveCount(0);
  await page.getByRole("link", { name: "Admin console" }).click();
  await expect(page.getByRole("table", { name: "Releases" })).toBeVisible();
  await expect(page.getByRole("button", { name: /Deploy main/ })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Roll back to this" })).toHaveCount(0);
  await page.getByRole("link", { name: "Environment variables" }).click();
  await expect(page.getByRole("button", { name: "Add variable" })).toHaveCount(0);
  await page.getByRole("button", { name: "Preview" }).click();
  await expect(page.getByRole("button", { name: "Add variable" })).toBeVisible();
});
