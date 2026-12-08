// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Which actions to offer. Permissions come from team RBAC
// (contracts/permissions.yaml): view, deploy:preview, deploy:production,
// rollback:*, promote, secrets:*, jobs:*, project:*, members:manage,
// roles:manage. /me lists, per membership, the role's permissions and the
// projects it is limited to. The API is the authority and answers 403 on
// its own; the dashboard only hides what it knows the user cannot do.
import { createContext, type ReactNode, useContext } from "react";

import type { Me, Schemas } from "./api.ts";

export type Permission = Schemas["PermissionName"];

/** undefined means "not known" (or a platform admin): allow, and let the API decide. */
export type Permissions = readonly string[] | undefined;

/** The actions whose permission depends on the environment. */
export type Family = "deploy" | "rollback" | "secrets";

/**
 * The permission an action needs on an environment kind or env var scope:
 * production stays production; preview and branch:<name> are preview.
 */
export function envPermission(family: Family, kindOrScope: string): Permission {
  return `${family}:${kindOrScope === "production" ? "production" : "preview"}`;
}

export function allows(perms: Permissions, permission: Permission): boolean {
  return !perms || perms.includes(permission);
}

/**
 * What the user may do in a team, on one project (projectId) or at team
 * level. A membership limited to some projects grants nothing on another
 * project, and only view at team level.
 */
export function permissionsFor(me: Me | undefined, teamId: string | undefined, projectId?: string): Permissions {
  if (!me) return undefined;
  const m = me.memberships.find((x) => x.team.id === teamId);
  if (!m) return me.platformAdmin ? undefined : [];
  if (m.projectIds.length === 0) return m.permissions;
  if (projectId) return m.projectIds.includes(projectId) ? m.permissions : [];
  return m.permissions.filter((p) => p === "view");
}

export type Can = (permission: Permission) => boolean;

const CanContext = createContext<Can>(() => true);

export function PermissionsProvider({ permissions, children }: { permissions: Permissions; children: ReactNode }) {
  return <CanContext.Provider value={(p) => allows(permissions, p)}>{children}</CanContext.Provider>;
}

/** can(permission) for the team (and project) in context. */
export function useCan(): Can {
  return useContext(CanContext);
}
