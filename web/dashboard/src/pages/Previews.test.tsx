// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";

import { api, type Build, type Environment, type Project } from "../api.ts";
import { PermissionsProvider, type Permissions } from "../permissions.tsx";
import { ApproveButton, PreviewTable } from "./Previews.tsx";

const wrap = (ui: ReactNode, perms: Permissions) =>
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <PermissionsProvider permissions={perms}>{ui}</PermissionsProvider>
      </QueryClientProvider>
    </MemoryRouter>,
  );

const project = { id: "prj_1", productionBranch: "main", preview: { mode: "pr" }, protection: { previews: true, production: false } } as Project;
const preview = (over: Partial<Environment>): Environment =>
  ({ id: "env_1", projectId: "prj_1", kind: "preview", ref: { branch: "feature", pullRequest: 7 }, hostname: "web-pr-7.apps.acme.com", url: "https://web-pr-7.apps.acme.com", state: "running", ...over }) as Environment;

describe("PreviewTable", () => {
  it("offers wake for a sleeping preview, and promote, share and delete to a member who may", () => {
    wrap(<PreviewTable project={project} previews={[preview({ state: "sleeping", currentReleaseId: "rel_1" })]} />, ["view", "deploy:preview", "promote"]);
    for (const name of ["Wake", "Share link", "Promote to production", "Delete"]) expect(screen.getByRole("button", { name })).toBeTruthy();
  });

  it("hides what the role cannot do and deleted previews", () => {
    wrap(<PreviewTable project={project} previews={[preview({ currentReleaseId: "rel_1" }), preview({ id: "env_2", state: "deleted", hostname: "gone.apps.acme.com" })]} />, ["view"]);
    expect(screen.queryByRole("button", { name: "Promote to production" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Delete" })).toBeNull();
    expect(screen.queryByText("gone.apps.acme.com")).toBeNull();
    expect(screen.queryByRole("button", { name: "Wake" })).toBeNull();
  });

  it("marks a preview that counts toward the cap", () => {
    wrap(<PreviewTable project={project} previews={[preview({ countsTowardCap: true })]} />, undefined);
    expect(screen.getByText("counts toward cap")).toBeTruthy();
  });
});

describe("ApproveButton", () => {
  const build = { id: "bld_1", projectId: "prj_1", status: "awaiting_approval", fromFork: true } as Build;
  it("shows for a fork build awaiting approval", () => {
    wrap(<ApproveButton build={build} />, ["view", "deploy:preview"]);
    expect(screen.getByRole("button", { name: "Approve fork build" })).toBeTruthy();
  });
  it("hides without deploy:preview or once approved", () => {
    wrap(<ApproveButton build={build} />, ["view"]);
    wrap(<ApproveButton build={{ ...build, status: "queued" }} />, ["view", "deploy:preview"]);
    expect(screen.queryByRole("button", { name: "Approve fork build" })).toBeNull();
  });
  it("shows the error when the approval fails", async () => {
    // Node's Request refuses the client's relative URL, so fake the call, not fetch.
    const post = vi.spyOn(api, "POST").mockResolvedValue({ error: { error: { code: "conflict", message: "already approved" } }, response: new Response(null, { status: 409 }) } as never);
    wrap(<ApproveButton build={build} />, ["view", "deploy:preview"]);
    fireEvent.click(screen.getByRole("button", { name: "Approve fork build" }));
    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("already approved"));
    post.mockRestore();
  });
});
