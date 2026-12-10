// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";

import type { Schemas } from "../../api.ts";
import { AdminsList, TeamsTable, UsersTable } from "./AdminLists.tsx";
import { SettingsForm } from "./AdminSettings.tsx";
import { quotaFromForm, quotaToForm, splitList } from "./quota.ts";

const team = { id: "team_a", slug: "a", name: "Team A", namespace: "ployd-t-a" };
const settings: Schemas["InstallSettings"] = {
  mainDomain: "apps.acme.com",
  platformAdmins: ["dana@acme.com"],
  maxPreviews: 10,
  previewIdleMinutes: 15,
  previewWhenFull: "sleep_lru",
  signIn: { githubOrganizations: ["acme"] },
  teamQuota: { cpu: "8", memory: "16Gi", pods: 100 },
  retention: { logsDays: 14, metricsDays: 30, buildHistoryDays: 90, jobRunsDays: 30 },
};

describe("quota form helpers", () => {
  it("keeps valid quantities, drops empty ones and reports bad ones", () => {
    expect(quotaFromForm({ cpu: "4", memory: "", pods: "20" })).toEqual({ quota: { cpu: "4", pods: 20 }, errors: [] });
    const bad = quotaFromForm({ cpu: "lots", pods: "0" });
    expect(bad.errors).toHaveLength(2);
    expect(quotaToForm({ cpu: "2" }).cpu).toBe("2");
    expect(quotaToForm(undefined).cpu).toBe("");
    expect(splitList("a, b,, c\nd")).toEqual(["a", "b", "c", "d"]);
  });
});

describe("SettingsForm", () => {
  it("sends the team quota and retention with the other settings", () => {
    const onSave = vi.fn();
    render(<SettingsForm settings={settings} onSave={onSave} />);
    fireEvent.change(screen.getByLabelText(/^CPU/), { target: { value: "4" } });
    fireEvent.click(screen.getByRole("button", { name: /save/i }));
    expect(onSave).toHaveBeenCalledTimes(1);
    const body = onSave.mock.calls[0][0] as Schemas["InstallSettingsUpdate"];
    expect(body.teamQuota).toMatchObject({ cpu: "4", memory: "16Gi", pods: 100 });
    expect(body.retention).toMatchObject({ jobRunsDays: 30 });
    expect(body.signIn?.githubOrganizations).toEqual(["acme"]);
    expect(body).not.toHaveProperty("platformAdmins");
  });

  it("refuses to send a bad quantity", () => {
    const onSave = vi.fn();
    render(<SettingsForm settings={settings} onSave={onSave} />);
    fireEvent.change(screen.getByLabelText(/^CPU/), { target: { value: "lots" } });
    fireEvent.click(screen.getByRole("button", { name: /save/i }));
    expect(onSave).not.toHaveBeenCalled();
    expect(screen.getByText(/not a Kubernetes quantity/)).toBeTruthy();
  });
});

describe("admin lists", () => {
  it("shows users with their teams and the platform admin badge", () => {
    render(
      <UsersTable
        users={[
          { user: { id: "usr_1", name: "Dana", email: "dana@acme.com" }, platformAdmin: true, teams: [{ team, roleId: "rol_1", roleName: "Admin", projectIds: [] }] },
          { user: { id: "usr_2", name: "Sam" }, platformAdmin: false, teams: [] },
        ]}
      />,
    );
    expect(screen.getByText("Platform admin")).toBeTruthy();
    expect(screen.getByText(/a: Admin/)).toBeTruthy();
    expect(screen.getByText("No team")).toBeTruthy();
  });

  it("shows each team's quota and opens the editor", () => {
    const onEdit = vi.fn();
    render(<TeamsTable teams={[team, { ...team, id: "team_b", slug: "b", quota: { cpu: "2" } }]} defaults={settings.teamQuota} onEdit={onEdit} />);
    expect(screen.getByText(/^8 CPU/)).toBeTruthy();
    expect(screen.getByText(/^2 CPU · 16Gi memory/)).toBeTruthy();
    expect(screen.getByText("Own quota")).toBeTruthy();
    fireEvent.click(screen.getAllByRole("button", { name: "Edit quota" })[1]);
    expect(onEdit).toHaveBeenCalledWith(expect.objectContaining({ id: "team_b" }));
  });

  it("lists platform admins read-only", () => {
    render(
      <MemoryRouter>
        <AdminsList admins={["dana@acme.com"]} />
      </MemoryRouter>,
    );
    expect(screen.getByText("dana@acme.com")).toBeTruthy();
    expect(screen.queryByRole("button")).toBeNull();
    expect(screen.queryByRole("textbox")).toBeNull();
  });
});
