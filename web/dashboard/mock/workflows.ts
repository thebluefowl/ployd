// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Workflows (WP-25) for the mock API: CRUD, secrets by name only, manual
// runs that succeed at once with one attempt per step. Validation is only
// what a test needs: a name, a step id and a known step type.
import type { Schemas } from "@ployd/api-client";

import { MockError, type MockStore, newId } from "./store.ts";

type Workflow = Schemas["Workflow"];
type Input = Schemas["WorkflowInput"];
type Run = Schemas["WorkflowRun"];

const TYPES = ["http", "slack", "email", "github", "ployd", "filter", "branch", "for_each", "delay", "transform", "javascript"];

export class MockWorkflows {
  readonly flows = new Map<string, Workflow>();
  readonly runs = new Map<string, Run>();
  private readonly store: MockStore;

  constructor(store: MockStore) {
    this.store = store;
  }

  clear(): void {
    this.flows.clear();
    this.runs.clear();
  }

  list(teamId: string): { items: Workflow[] } {
    return { items: [...this.flows.values()].filter((w) => w.teamId === teamId) };
  }

  get(id: string): Workflow {
    const w = this.flows.get(id);
    if (!w) throw new MockError(404, "not_found", "No such workflow");
    return w;
  }

  private check(b: Input): void {
    if (!b.name || b.name.length > 100) throw new MockError(400, "bad_request", "name is required (at most 100 characters)");
    if (!b.steps?.length) throw new MockError(400, "bad_request", "at least one step is required");
    for (const s of b.steps) {
      if (!/^[a-z][a-z0-9_]{0,31}$/.test(s.id)) throw new MockError(400, "bad_request", `step ${s.id}: id must be lowercase letters, digits and underscores`);
      if (!TYPES.includes(s.type)) throw new MockError(400, "bad_request", `step ${s.id}: unknown type ${s.type}`);
    }
  }

  create(teamId: string, b: Input): Workflow {
    this.check(b);
    const t = new Date().toISOString();
    const w: Workflow = { id: newId("wfl"), teamId, name: b.name, enabled: b.enabled ?? false, version: 1, trigger: b.trigger, steps: b.steps, secretNames: Object.keys(b.secrets ?? {}), createdAt: t, updatedAt: t };
    this.flows.set(w.id, w);
    return w;
  }

  update(id: string, b: Input): Workflow {
    const w = this.get(id);
    this.check(b);
    const changed = JSON.stringify([w.trigger, w.steps]) !== JSON.stringify([b.trigger, b.steps]);
    const next: Workflow = { ...w, name: b.name, enabled: b.enabled ?? false, trigger: b.trigger, steps: b.steps, secretNames: Object.keys(b.secrets ?? {}), version: w.version + (changed ? 1 : 0), updatedAt: new Date().toISOString() };
    this.flows.set(id, next);
    return next;
  }

  delete(id: string): void {
    this.get(id);
    this.flows.delete(id);
    for (const r of [...this.runs.values()]) if (r.workflowId === id) this.runs.delete(r.id);
  }

  listRuns(id: string): Run[] {
    this.get(id);
    return [...this.runs.values()].filter((r) => r.workflowId === id).map((r) => ({ ...r, attempts: undefined })).sort((a, b) => b.startedAt.localeCompare(a.startedAt) || b.id.localeCompare(a.id));
  }

  run(id: string, input?: Record<string, unknown>): Run {
    const w = this.get(id);
    const t = new Date().toISOString();
    const run: Run = {
      id: newId("wfr"),
      workflowId: id,
      version: w.version,
      status: "succeeded",
      triggerKind: "manual",
      input: { body: input ?? {} },
      output: {},
      startedAt: t,
      finishedAt: t,
      attempts: w.steps.map((s) => ({ step: s.id, attempt: 1, status: "succeeded" as const, input: s.input ?? {}, output: { ok: true }, startedAt: t, finishedAt: t })),
    };
    this.runs.set(run.id, run);
    return run;
  }

  getRun(id: string): Run {
    const r = this.runs.get(id);
    if (!r) throw new MockError(404, "not_found", "No such run");
    return r;
  }
}
