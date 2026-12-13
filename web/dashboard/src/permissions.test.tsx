// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import type { Me } from "./api.ts";
import { allows, envPermission, PermissionsProvider, permissionsFor, useCan } from "./permissions.tsx";

const DEVELOPER = ["view", "deploy:preview", "rollback:preview", "secrets:preview", "jobs:run", "jobs:edit", "workflows:edit", "project:create"];

describe("envPermission", () => {
  it("splits deploy, rollback and secrets by environment", () => {
    expect(envPermission("deploy", "production")).toBe("deploy:production");
    expect(envPermission("deploy", "preview")).toBe("deploy:preview");
    expect(envPermission("rollback", "production")).toBe("rollback:production");
    // A preview permission also covers branch-scoped env vars.
    expect(envPermission("secrets", "branch:feature/x")).toBe("secrets:preview");
  });
});

describe("allows", () => {
  it("allows everything when the permissions are not known", () => {
    expect(allows(undefined, "deploy:production")).toBe(true);
  });
  it("follows the developer template", () => {
    expect(allows(DEVELOPER, "deploy:preview")).toBe(true);
    expect(allows(DEVELOPER, "deploy:production")).toBe(false);
    expect(allows(DEVELOPER, "promote")).toBe(false);
    expect(allows(DEVELOPER, "secrets:production")).toBe(false);
    expect(allows(DEVELOPER, "project:create")).toBe(true);
    expect(allows(DEVELOPER, "project:admin")).toBe(false);
    expect(allows([], "view")).toBe(false);
  });
});

describe("permissionsFor", () => {
  const team = { id: "team_a", slug: "a", name: "A", namespace: "ployd-t-a" };
  const me = (projectIds: string[] = [], platformAdmin = false): Me => ({
    user: { id: "usr_1", name: "U" },
    platformAdmin,
    memberships: [{ team, roleId: "rol_1", roleName: "Developer", projectIds, permissions: DEVELOPER as Me["memberships"][number]["permissions"] }],
  });
  it("reads the membership's permissions", () => {
    expect(permissionsFor(me(), "team_a")).toEqual(DEVELOPER);
    expect(permissionsFor(me(), "team_a", "prj_1")).toEqual(DEVELOPER);
  });
  it("limits a membership with a project list", () => {
    expect(permissionsFor(me(["prj_1"]), "team_a", "prj_1")).toEqual(DEVELOPER);
    expect(permissionsFor(me(["prj_1"]), "team_a", "prj_2")).toEqual([]);
    expect(permissionsFor(me(["prj_1"]), "team_a")).toEqual(["view"]);
  });
  it("grants nothing in another team, except to a platform admin", () => {
    expect(permissionsFor(me(), "team_b")).toEqual([]);
    expect(permissionsFor(me([], true), "team_b")).toBeUndefined();
    expect(permissionsFor(undefined, "team_a")).toBeUndefined();
  });
});

function Probe() {
  const can = useCan();
  return <span>{can("deploy:production") ? "yes" : "no"}</span>;
}

it("useCan reads the provider", () => {
  render(
    <PermissionsProvider permissions={DEVELOPER}>
      <Probe />
    </PermissionsProvider>,
  );
  expect(screen.getByText("no")).toBeTruthy();
});

it("gives a platform admin everything, even with a limited membership", () => {
  const me = { platformAdmin: true, memberships: [{ team: { id: "t1" }, permissions: ["view"], projectIds: [] }] } as unknown as Me;
  expect(permissionsFor(me, "t1")).toBeUndefined();
});
