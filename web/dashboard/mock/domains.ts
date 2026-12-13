// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Custom domains (WP-17) for the mock API. Kept apart from store.ts so the
// mock's main store stays as it was; the state here follows the real API's
// rules closely enough to show the Domains tab: one project per hostname,
// names under the main domain refused, a "Check now" that moves a domain
// from pending to active.
import type { Schemas } from "@ployd/api-client";

import { MockError, type MockStore, newId } from "./store.ts";

type Domain = Schemas["Domain"];

const HOST = /^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/;

export class MockDomains {
  readonly items = new Map<string, Domain>();
  private readonly tokens = new Map<string, string>();

  private readonly store: MockStore;

  constructor(store: MockStore) {
    this.store = store;
  }

  clear(): void {
    this.items.clear();
    this.tokens.clear();
  }

  list(projectId: string): { items: Domain[] } {
    this.store.project(projectId);
    return { items: [...this.items.values()].filter((d) => d.projectId === projectId) };
  }

  get(id: string): Domain {
    const d = this.items.get(id);
    if (!d) throw new MockError(404, "not_found", "No such domain");
    return d;
  }

  create(projectId: string, body: { hostname?: string; environmentId?: string }): Domain {
    this.store.project(projectId);
    const hostname = (body.hostname ?? "").trim().toLowerCase().replace(/\.$/, "");
    if (!HOST.test(hostname)) throw new MockError(400, "bad_request", "Not a valid hostname");
    const main = this.store.mainDomain;
    if (hostname === main || hostname.endsWith(`.${main}`)) {
      throw new MockError(409, "hostname_reserved", `Names under ${main} are Ployd's own`);
    }
    // A domain of a project that is gone (or reset away) no longer holds its name.
    if ([...this.items.values()].some((d) => d.hostname === hostname && this.store.projects.has(d.projectId))) {
      throw new MockError(409, "hostname_taken", `${hostname} is already used by a project`);
    }
    const env = body.environmentId ? this.store.environments.get(body.environmentId) : [...this.store.environments.values()].find((e) => e.projectId === projectId && e.kind === "production");
    if (!env || env.projectId !== projectId) throw new MockError(400, "bad_request", "No such environment in this project");
    let token = this.tokens.get(projectId);
    if (!token) {
      token = `ployd-${newId("t").slice(2, 34)}`;
      this.tokens.set(projectId, token);
    }
    const d: Domain = {
      id: newId("dom"),
      projectId,
      environmentId: env.id,
      hostname,
      state: "pending_dns",
      dns: { target: `cname.${main}`, ownershipRecord: `_ployd-challenge.${hostname}`, ownershipValue: token, addresses: ["203.0.113.7"] },
    };
    this.items.set(d.id, d);
    return d;
  }

  /** Each check moves a domain one step on, as if the records were added. */
  verify(id: string): Domain {
    const d = this.get(id);
    const next: Record<string, Domain["state"]> = { pending_dns: "pending_ownership", pending_ownership: "pending_certificate", pending_certificate: "active", error: "pending_dns" };
    const updated: Domain = { ...d, state: next[d.state] ?? d.state, lastCheckedAt: new Date().toISOString() };
    this.items.set(id, updated);
    return updated;
  }

  delete(id: string): void {
    this.get(id);
    this.items.delete(id);
  }
}
