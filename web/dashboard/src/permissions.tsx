// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Which actions to offer. Permissions come from team RBAC (deploy, rollback,
// env.write, secret.reveal, project.update, ... each optionally scoped to
// production or preview). The API is the authority and answers 403 on its
// own; the dashboard only hides or disables what it knows the user cannot
// do. While the API does not say (no grants on /me), everything is offered.
import { createContext, type ReactNode, useContext } from "react";

import type { Me } from "./api.ts";

export type Scope = "production" | "preview";

export interface Grant {
  permission: string;
  /** Empty or absent: every scope. */
  scopes?: string[];
}

/** undefined means "not known": allow, and let the API decide. */
export type Grants = Grant[] | undefined;

/** An env var scope or environment kind, as an RBAC scope. */
export function scopeOf(scopeOrKind: string | undefined): Scope | undefined {
  if (!scopeOrKind) return undefined;
  return scopeOrKind === "production" ? "production" : "preview";
}

export function allows(grants: Grants, permission: string, scope?: string): boolean {
  if (!grants) return true;
  const s = scopeOf(scope);
  return grants.some((g) => g.permission === permission && (!s || !g.scopes?.length || g.scopes.includes(s)));
}

type Membership = Me["memberships"][number] & { grants?: unknown; permissions?: unknown };

/**
 * The default source: grants the API lists on the user's membership of the
 * team (`grants` or `permissions`, as [{permission, scopes}]), if it lists
 * any. Swap it with setGrantsSource when the RBAC contract settles.
 */
let grantsSource = (me: Me | undefined, teamId: string | undefined): Grants => {
  const m = me?.memberships.find((x) => x.team.id === teamId) as Membership | undefined;
  const list = m?.grants ?? m?.permissions;
  return Array.isArray(list) ? (list as Grant[]) : undefined;
};

export function setGrantsSource(fn: typeof grantsSource): void {
  grantsSource = fn;
}

export function grantsFor(me: Me | undefined, teamId: string | undefined): Grants {
  return grantsSource(me, teamId);
}

export type Can = (permission: string, scope?: string) => boolean;

const CanContext = createContext<Can>(() => true);

export function PermissionsProvider({ grants, children }: { grants: Grants; children: ReactNode }) {
  return <CanContext.Provider value={(p, s) => allows(grants, p, s)}>{children}</CanContext.Provider>;
}

/** can(permission, scope) for the team in context. */
export function useCan(): Can {
  return useContext(CanContext);
}
