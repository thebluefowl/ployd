// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Outlet, Route, Routes } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api, type Project } from "../api.ts";
import { PermissionsProvider, type Permissions } from "../permissions.tsx";
import { Import } from "./Import.tsx";

const project = (over: Partial<Project> = {}) => ({ id: "prj_1", productionBranch: "main", runtimePublicEnv: false, githubWriteAccess: false, ...over }) as Project;

const wrap = (p: Project, perms: Permissions) =>
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <PermissionsProvider permissions={perms}>
          <Routes>
            <Route element={<Outlet context={p} />}>
              <Route index element={<Import />} />
            </Route>
          </Routes>
        </PermissionsProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  );

const ok = (data: unknown) => ({ data, response: { ok: true } }) as never;

afterEach(() => vi.restoreAllMocks());

describe("Import", () => {
  it("needs project:admin", () => {
    wrap(project(), ["view"]);
    expect(screen.queryByRole("button", { name: "Preview" })).toBeNull();
  });

  it("previews the conversion with its warnings, and opens a PR only with write access", async () => {
    const post = vi.spyOn(api, "POST").mockImplementation(((path: string) => {
      if (path.endsWith("/preview"))
        return Promise.resolve(ok({ ploydToml: '[build]\nframework = "nextjs"\n', warnings: ["regions: not supported by Ployd, not imported"], envKeys: ["A"], skippedEnvKeys: ["VERCEL_URL"] }));
      return Promise.resolve(ok({ number: 3, url: "https://github.com/acme/web/pull/3" }));
    }) as never);
    wrap(project({ githubWriteAccess: true }), ["view", "project:admin"]);
    fireEvent.change(screen.getByLabelText(/^\.env/), { target: { value: "A=1\nVERCEL_URL=x" } });
    fireEvent.click(screen.getByRole("button", { name: "Preview" }));
    await screen.findByLabelText("Converted ployd.toml");
    expect(screen.getByText(/regions: not supported/)).toBeTruthy();
    expect(screen.getByText("VERCEL_URL")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Download ployd.toml" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Create env vars" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Open PR" }));
    await waitFor(() => expect(screen.getByText(/pull request #3/)).toBeTruthy());
    expect(post).toHaveBeenCalledTimes(2);
  });

  it("disables Open PR without GitHub write access", async () => {
    vi.spyOn(api, "POST").mockResolvedValue(ok({ ploydToml: "", warnings: [], envKeys: [], skippedEnvKeys: [] }));
    wrap(project(), undefined);
    fireEvent.click(screen.getByRole("button", { name: "Preview" }));
    await screen.findByLabelText("Converted ployd.toml");
    expect((screen.getByRole("button", { name: "Open PR" }) as HTMLButtonElement).disabled).toBe(true);
  });
});
