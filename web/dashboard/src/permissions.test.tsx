// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import type { Me } from "./api.ts";
import { allows, grantsFor, PermissionsProvider, useCan } from "./permissions.tsx";

describe("allows", () => {
  const grants = [{ permission: "deploy", scopes: ["preview"] }, { permission: "env.write" }, { permission: "rollback", scopes: [] }];

  it("allows everything when the API says nothing", () => {
    expect(allows(undefined, "deploy", "production")).toBe(true);
  });
  it("matches scoped grants by environment kind", () => {
    expect(allows(grants, "deploy", "preview")).toBe(true);
    expect(allows(grants, "deploy", "production")).toBe(false);
    expect(allows(grants, "deploy", "branch:feature/x")).toBe(true);
  });
  it("treats no scopes or an empty list as every scope", () => {
    expect(allows(grants, "env.write", "production")).toBe(true);
    expect(allows(grants, "rollback", "production")).toBe(true);
  });
  it("refuses a permission that is not granted", () => {
    expect(allows(grants, "secret.reveal", "preview")).toBe(false);
    expect(allows([], "project.create")).toBe(false);
  });
});

describe("grantsFor", () => {
  const team = { id: "team_a", slug: "a", name: "A", namespace: "ployd-t-a" };
  const me = (extra: object): Me => ({ user: { id: "usr_1", name: "U" }, platformAdmin: false, memberships: [{ team, role: "developer", ...extra }] });
  it("reads grants listed on the membership", () => {
    expect(grantsFor(me({ grants: [{ permission: "deploy" }] }), "team_a")).toEqual([{ permission: "deploy" }]);
    expect(grantsFor(me({ permissions: [{ permission: "x" }] }), "team_a")).toEqual([{ permission: "x" }]);
  });
  it("is undefined (allow) without them or for another team", () => {
    expect(grantsFor(me({}), "team_a")).toBeUndefined();
    expect(grantsFor(me({ grants: [] }), "team_b")).toBeUndefined();
  });
});

function Probe() {
  const can = useCan();
  return <span>{can("deploy", "production") ? "yes" : "no"}</span>;
}

it("useCan reads the provider", () => {
  render(
    <PermissionsProvider grants={[{ permission: "deploy", scopes: ["preview"] }]}>
      <Probe />
    </PermissionsProvider>,
  );
  expect(screen.getByText("no")).toBeTruthy();
});
