// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";

import type { Me } from "../api.ts";
import { Badge } from "./Badge.tsx";
import { Button, buttonClass } from "./Button.tsx";
import { EmptyState } from "./EmptyState.tsx";
import { TextField } from "./Field.tsx";
import { PageHeader } from "./PageHeader.tsx";
import { Sidebar } from "./Sidebar.tsx";
import { Table } from "./Table.tsx";
import { StatusPill, statusLabel } from "./ui.tsx";

const team = (id: string, name: string) => ({ id, name, slug: name.toLowerCase() }) as Me["memberships"][number]["team"];
const me = (platformAdmin: boolean): Me => ({
  user: { id: "usr_1", name: "Dana Admin", githubLogin: "dana" },
  platformAdmin,
  memberships: [
    { team: team("tm_1", "Acme"), roleId: "r1", roleName: "Owner", projectIds: [], permissions: [] },
    { team: team("tm_2", "Example"), roleId: "r2", roleName: "Viewer", projectIds: [], permissions: [] },
  ],
});

describe("Button", () => {
  it("never submits a form by default and maps variants to classes", () => {
    render(<Button variant="primary">Save</Button>);
    const b = screen.getByRole("button", { name: "Save" });
    expect(b.getAttribute("type")).toBe("button");
    expect(b.className).toBe("btn btn-primary");
    expect(buttonClass()).toBe("btn");
    expect(buttonClass("danger", "small", "x")).toBe("btn btn-danger btn-small x");
  });
});

describe("TextField", () => {
  it("labels the input and ties the hint and error to it", () => {
    render(<TextField label="Project name" hint="Lowercase letters" error="Taken" defaultValue="web" />);
    const input = screen.getByLabelText("Project name");
    expect(input.getAttribute("aria-invalid")).toBe("true");
    const ids = input.getAttribute("aria-describedby")!.split(" ");
    expect(ids.map((id) => document.getElementById(id)?.textContent)).toEqual(["Lowercase letters", "Taken"]);
  });

  it("is valid and undescribed without hint or error", () => {
    render(<TextField label="Branch" />);
    const input = screen.getByLabelText("Branch");
    expect(input.hasAttribute("aria-invalid")).toBe(false);
    expect(input.hasAttribute("aria-describedby")).toBe(false);
  });
});

describe("Badge and StatusPill", () => {
  it("tints a badge by tone", () => {
    render(<Badge tone="warn">paused</Badge>);
    expect(screen.getByText("paused").className).toBe("badge badge-warn");
  });

  it("writes a status in sentence case and keeps the raw value", () => {
    expect(statusLabel("awaiting_approval")).toBe("Awaiting approval");
    const { container } = render(<StatusPill status="failed" />);
    const pill = container.querySelector("[data-status=failed]")!;
    expect(pill.textContent).toBe("Failed");
    expect(pill.className).toContain("pill-bad");
  });
});

describe("Table", () => {
  const columns = [{ header: "Name", cell: (r: { id: string }) => r.id }];

  it("renders a labelled table of rows", () => {
    render(<Table label="Things" columns={columns} rows={[{ id: "a" }, { id: "b" }]} rowKey={(r) => r.id} />);
    const t = screen.getByRole("table", { name: "Things" });
    expect(within(t).getAllByRole("row")).toHaveLength(3);
  });

  it("shows the empty state instead of an empty table", () => {
    render(<Table label="Things" columns={columns} rows={[]} rowKey={(r) => r.id} empty={<EmptyState title="Nothing yet">Add one.</EmptyState>} />);
    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.getByRole("heading", { name: "Nothing yet" })).toBeTruthy();
  });
});

describe("PageHeader", () => {
  it("makes the last crumb the heading when there is no title", () => {
    render(
      <MemoryRouter>
        <PageHeader crumbs={[{ label: "Acme" }, { label: "Projects" }]} actions={<button>New project</button>} />
      </MemoryRouter>,
    );
    expect(screen.getByRole("heading", { level: 1 }).textContent).toBe("Projects");
    expect(screen.getByRole("navigation", { name: "Breadcrumb" }).textContent).toContain("Acme");
  });

  it("links crumbs and shows a separate title with a description", () => {
    render(
      <MemoryRouter>
        <PageHeader crumbs={[{ label: "Projects", to: "/" }, { label: "web" }]} title="web" description="acme/web" />
      </MemoryRouter>,
    );
    expect(screen.getByRole("link", { name: "Projects" }).getAttribute("href")).toBe("/");
    expect(screen.getByRole("heading", { level: 1 }).textContent).toBe("web");
    expect(screen.getByText("acme/web")).toBeTruthy();
  });
});

describe("Sidebar", () => {
  const renderAt = (path: string, m: Me, onPick = vi.fn(), onSignOut = vi.fn()) =>
    render(
      <MemoryRouter initialEntries={[path]}>
        <Sidebar me={m} teamId="tm_1" onPickTeam={onPick} onSignOut={onSignOut} projectCount={3} />
      </MemoryRouter>,
    );

  it("marks Projects current inside a project and shows the count", () => {
    renderAt("/projects/prj_1/env", me(false));
    const link = screen.getByRole("link", { name: /Projects/ });
    expect(link.getAttribute("aria-current")).toBe("page");
    expect(link.textContent).toContain("3");
    expect(screen.queryByRole("link", { name: "Control plane" })).toBeNull();
  });

  it("shows the control plane to platform admins only", () => {
    renderAt("/admin", me(true));
    expect(screen.getByRole("link", { name: "Control plane" }).getAttribute("aria-current")).toBe("page");
  });

  it("switches team from the menu, which Escape closes", () => {
    const onPick = vi.fn();
    renderAt("/", me(false), onPick);
    const sw = screen.getByRole("button", { name: "Switch team, current: Acme" });
    fireEvent.click(sw);
    expect(sw.getAttribute("aria-expanded")).toBe("true");
    fireEvent.keyDown(document, { key: "Escape" });
    expect(screen.queryByText("Your teams")).toBeNull();
    fireEvent.click(sw);
    fireEvent.click(screen.getByRole("button", { name: /Example/ }));
    expect(onPick).toHaveBeenCalledWith("tm_2");
  });

  it("signs out from the account menu", () => {
    const onSignOut = vi.fn();
    renderAt("/", me(false), vi.fn(), onSignOut);
    fireEvent.click(screen.getByRole("button", { name: "Account menu" }));
    expect(screen.getByRole("link", { name: "API tokens" }).getAttribute("href")).toBe("/tokens");
    fireEvent.click(screen.getByRole("button", { name: "Sign out" }));
    expect(onSignOut).toHaveBeenCalled();
  });
});
