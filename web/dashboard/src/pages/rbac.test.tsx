// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it } from "vitest";

import type { EnvVar, Project, Role, Schemas } from "../api.ts";
import { RevealDialog } from "../components/RevealDialog.tsx";
import { EditVar } from "./EnvVars.tsx";
import { canToggle, RoleEditor } from "./Team.tsx";

const wrap = (ui: ReactNode) => render(<QueryClientProvider client={new QueryClient()}>{ui}</QueryClientProvider>);

const catalogue = [
  { name: "view", description: "See", environment: "none" },
  { name: "deploy:production", description: "Deploy prod", environment: "production" },
  { name: "secrets:production", description: "Prod secrets", environment: "production" },
] as Schemas["Permission"][];

describe("canToggle", () => {
  it("grants only what the editor holds, and always lets one take a permission off", () => {
    expect(canToggle(["view"], "deploy:production", false)).toBe(false);
    expect(canToggle(["view"], "deploy:production", true)).toBe(true);
    expect(canToggle(["view", "deploy:production"], "deploy:production", false)).toBe(true);
    expect(canToggle(undefined, "secrets:production", false)).toBe(true); // platform admin
  });
});

describe("RoleEditor", () => {
  it("disables the permissions the editor cannot grant", () => {
    const role = { id: "rol_1", teamId: "team_1", name: "Release manager", template: "custom", permissions: ["view"], memberCount: 0 } as Role;
    wrap(<RoleEditor teamId="team_1" role={role} catalogue={catalogue} mine={["view", "deploy:production", "roles:manage"]} onDone={() => {}} />);
    const box = (name: string) => screen.getByText(name).closest("label")!.querySelector("input")!;
    expect(box("view").checked).toBe(true);
    expect(box("deploy:production").disabled).toBe(false);
    expect(box("secrets:production").disabled).toBe(true);
    expect(screen.getByRole("button", { name: "Delete role" })).toBeTruthy();
  });

  it("offers no delete for a default role", () => {
    const role = { id: "rol_2", teamId: "team_1", name: "Owner", template: "owner", permissions: ["view"], memberCount: 1 } as Role;
    wrap(<RoleEditor teamId="team_1" role={role} catalogue={catalogue} mine={undefined} onDone={() => {}} />);
    expect(screen.queryByRole("button", { name: "Delete role" })).toBeNull();
  });
});

describe("RevealDialog", () => {
  it("needs a reason of at least 10 characters and says the read is audited", () => {
    const v = { id: "var_1", key: "DATABASE_URL", kind: "runtime", scope: "production", updatedAt: "2026-12-10T00:00:00Z" } as EnvVar;
    wrap(<RevealDialog v={v} onClose={() => {}} />);
    const d = screen.getByRole("dialog");
    expect(d.textContent).toContain("audit log");
    expect(d.textContent).toContain("owners are notified");
    const btn = screen.getByRole("button", { name: "Reveal value" }) as HTMLButtonElement;
    expect(btn.disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Reason"), { target: { value: "too short" } });
    expect(btn.disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Reason"), { target: { value: "Incident 42: database host" } });
    expect(btn.disabled).toBe(false);
  });
});

describe("EditVar", () => {
  const v = { id: "env_1", key: "DB_PASSWORD", kind: "runtime", scope: "production" } as EnvVar;
  const project = { id: "prj_1", runtimePublicEnv: true } as Project;
  it("will not make an existing secret Public without a new value", () => {
    wrap(<EditVar project={project} v={v} onClose={() => {}} onSaved={() => {}} />);
    fireEvent.click(screen.getByLabelText(/Public/));
    expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(screen.getByLabelText(/New value/), { target: { value: "x" } });
    expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(false);
  });
});
