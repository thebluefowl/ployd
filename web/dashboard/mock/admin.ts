// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The platform admin area in the mock (WP-18 c): install settings that
// persist across requests, the users list and per-team quotas.
import type { Schemas } from "@ployd/api-client";

import { MockError, type MockStore } from "./store.ts";

type InstallSettings = Schemas["InstallSettings"];
type InstallSettingsUpdate = Schemas["InstallSettingsUpdate"];
type TeamQuota = Schemas["TeamQuota"];
type Team = Schemas["Team"];
type AdminUser = Schemas["AdminUser"];

const DEFAULT_QUOTA: TeamQuota = {
  cpu: "8",
  memory: "16Gi",
  storage: "50Gi",
  pods: 100,
  maxReplicas: 4,
  defaultCpuRequest: "100m",
  defaultMemoryRequest: "256Mi",
  defaultMemoryLimit: "512Mi",
};
const QUANTITY = /^[0-9]+(\.[0-9]+)?(m|k|M|G|T|Ki|Mi|Gi|Ti)?$/;

export class AdminMock {
  private settings!: InstallSettings;
  private quotas = new Map<string, TeamQuota>();
  private readonly store: MockStore;

  constructor(store: MockStore) {
    this.store = store;
    this.reset();
  }

  reset(): void {
    this.quotas.clear();
    this.settings = {
      mainDomain: this.store.mainDomain,
      platformAdmins: ["dana@acme.com"],
      maxPreviews: 10,
      previewIdleMinutes: 15,
      previewWhenFull: "sleep_lru",
      signIn: { githubOrganizations: ["acme"] },
      teamQuota: { ...DEFAULT_QUOTA },
      retention: { logsDays: 14, metricsDays: 30, buildHistoryDays: 90, jobRunsDays: 30 },
    };
  }

  install(): InstallSettings {
    return structuredClone(this.settings);
  }

  updateInstall(u: InstallSettingsUpdate): InstallSettings {
    if (u.maxPreviews !== undefined && (u.maxPreviews < 0 || u.maxPreviews > 10000)) throw new MockError(400, "bad_request", "maxPreviews must be 0..10000");
    if (u.teamQuota) checkQuota(u.teamQuota);
    const { teamQuota, retention, ...rest } = u;
    this.settings = { ...this.settings, ...rest };
    if (teamQuota) this.settings.teamQuota = { ...this.settings.teamQuota, ...strip(teamQuota) };
    if (retention) this.settings.retention = { ...this.settings.retention, ...strip(retention) };
    return this.install();
  }

  teams(): Team[] {
    return this.store.me.memberships.map((m) => this.team(m.team));
  }

  team(t: Team): Team {
    const q = this.quotas.get(t.id);
    return q ? { ...t, quota: q } : t;
  }

  setQuota(teamId: string, q: TeamQuota): Team {
    const m = this.store.me.memberships.find((x) => x.team.id === teamId);
    if (!m) throw new MockError(404, "not_found", "No such team");
    checkQuota(q);
    this.quotas.set(teamId, strip(q));
    return this.team(m.team);
  }

  usage(): Schemas["TeamUsage"] {
    const unavailableReason = "needs Prometheus (observability lite, full or external)";
    return {
      periodStart: "2026-12-01T00:00:00Z",
      periodEnd: "2027-01-01T00:00:00Z",
      items: [
        { key: "build_minutes", label: "Build minutes", unit: "minutes", used: 96, limit: 120, percent: 80, warning: true },
        { key: "concurrent_builds", label: "Concurrent builds", unit: "builds", used: 1, limit: 2, percent: 50, warning: false },
        { key: "cpu_hours", label: "CPU hours", unit: "hours", warning: false, unavailableReason },
        { key: "storage", label: "Storage", unit: "GiB", used: 12, limit: 50, percent: 24, warning: false },
      ],
      queuedBuilds: [],
    };
  }

  audit(query: URLSearchParams): Schemas["AuditLog"] {
    const all: Schemas["AuditLog"]["items"] = [
      { id: 2, at: "2026-12-18T10:00:00Z", actorType: "platform_admin", actorId: "usr_1", teamId: "team_1", action: "team.quota.update", targetType: "team", targetId: "team_1", details: {} },
      { id: 1, at: "2026-12-17T10:00:00Z", actorType: "user", actorId: "usr_1", action: "token.create", targetType: "token", targetId: "tok_1", details: { name: "ci" } },
    ];
    const action = query.get("action");
    return { items: all.filter((e) => !action || e.action === action) };
  }

  users(): AdminUser[] {
    const me = this.store.me;
    const admin = (email?: string, login?: string) => this.settings.platformAdmins.some((a) => a === email || a === login);
    const others: AdminUser[] = [
      { user: { id: "usr_01jf3v8k2m4n6p8r0s2t4v6y00", name: "Sam Developer", email: "sam@acme.com", githubLogin: "sam" }, platformAdmin: false, teams: [] },
    ];
    const team = me.memberships[0].team;
    others[0].teams = [{ team, roleId: "rol_01jf3v8q2m4n6p8r0s2t4v6x90", roleName: "Developer", projectIds: [] }];
    return [
      {
        user: me.user,
        platformAdmin: admin(me.user.email, me.user.githubLogin),
        teams: me.memberships.map((m) => ({ team: m.team, roleId: m.roleId, roleName: m.roleName, projectIds: m.projectIds })),
      },
      ...others,
    ];
  }
}

function strip<T extends object>(o: T): T {
  return Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined && v !== "")) as T;
}

function checkQuota(q: TeamQuota): void {
  for (const k of ["cpu", "memory", "storage", "defaultCpuRequest", "defaultMemoryRequest", "defaultMemoryLimit"] as const) {
    const v = q[k];
    if (v !== undefined && v !== "" && !QUANTITY.test(v)) throw new MockError(400, "bad_request", `${k}: "${v}" is not a Kubernetes quantity`);
  }
}
