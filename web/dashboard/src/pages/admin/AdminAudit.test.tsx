// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { AuditTable, auditQuery } from "./AdminAudit.tsx";

describe("auditQuery", () => {
  it("keeps set filters, trims them and turns dates into ISO times", () => {
    const q = auditQuery({ team: " team_1 ", actor: "", action: "secret.reveal", from: "2026-12-01T10:00", to: "not a date" });
    expect(q).toMatchObject({ team: "team_1", action: "secret.reveal" });
    expect(q.from).toMatch(/^2026-12-01T.*Z$/);
    expect(q).not.toHaveProperty("actor");
    expect(q).not.toHaveProperty("to");
  });
});

describe("AuditTable", () => {
  it("shows actor, action, target and details", () => {
    render(<AuditTable items={[{ id: 3, at: "2026-12-18T10:00:00Z", actorType: "platform_admin", actorId: "usr_1", teamId: "team_1", action: "secret.reveal", targetType: "env_var", targetId: "var_1", details: { reason: "incident" } }]} />);
    expect(screen.getByText("secret.reveal")).toBeTruthy();
    expect(screen.getByText("platform_admin")).toBeTruthy();
    expect(screen.getByText(/"reason":"incident"/)).toBeTruthy();
  });

  it("says when nothing matches", () => {
    render(<AuditTable items={[]} />);
    expect(screen.getByText("No entries match.")).toBeTruthy();
  });
});
