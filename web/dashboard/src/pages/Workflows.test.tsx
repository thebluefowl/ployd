// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { ApiError, type Workflow, type WorkflowRun } from "../api.ts";
import { PermissionsProvider } from "../permissions.tsx";
import { stepError } from "../../mock/workflows.ts";
import { blankStep, clean, describeCron, FIELDS, fieldsOf, prune, WorkflowForm } from "./WorkflowBuilder.tsx";
import { RunDetail, Workflows } from "./Workflows.tsx";

// A canned API: "METHOD /path/{param}" -> response data.
const replies = vi.hoisted(() => new Map<string, unknown>());
const sent = vi.hoisted(() => [] as { key: string; body: unknown }[]);
vi.mock("../api.ts", async (orig) => {
  const real = await orig<typeof import("../api.ts")>();
  const fake = (method: string) => (path: string, opts?: { body?: unknown }) => {
    sent.push({ key: `${method} ${path}`, body: opts?.body });
    return Promise.resolve({ data: replies.get(`${method} ${path}`), response: { ok: true } });
  };
  return { ...real, api: { GET: fake("GET"), PUT: fake("PUT"), POST: fake("POST"), DELETE: fake("DELETE") } };
});
vi.mock("../App.tsx", () => ({ useTeam: () => ({ teamId: "team_1" }) }));

const wf = (over: Partial<Workflow> = {}): Workflow => ({
  id: "wfl_1",
  teamId: "team_1",
  name: "Notify on failure",
  enabled: true,
  version: 2,
  trigger: { type: "event", events: ["deploy.failed"] },
  steps: [{ id: "notify", type: "slack", input: { url: "{{secrets.SLACK}}", text: "failed" } }],
  secretNames: ["SLACK"],
  createdAt: "2026-12-01T00:00:00Z",
  updatedAt: "2026-12-01T00:00:00Z",
  ...over,
});

const wrap = (ui: ReactNode, perms?: string[]) =>
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter>
        <PermissionsProvider permissions={perms}>{ui}</PermissionsProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );

beforeEach(() => {
  replies.clear();
  sent.length = 0;
});

describe("helpers", () => {
  it("describes common cron shapes", () => {
    expect(describeCron("*/30 * * * *")).toBe("every 30 minutes");
    expect(describeCron("0 6 * * 5")).toBe("every Friday at 06:00");
    expect(describeCron("15 3 * * *")).toBe("every day at 03:15");
    expect(describeCron("@hourly")).toBe("every hour");
    expect(describeCron("1 2")).toMatch(/Five fields/);
  });
  it("prunes empty values, nested too", () => {
    expect(prune([{ id: "a", input: { url: "", labels: [], n: 0, steps: [{ x: "", y: "z" }] } }])).toEqual([{ id: "a", input: { n: 0, steps: [{ y: "z" }] } }]);
  });
});

// A filled form per step type and action: what the builder saves must pass the server's Validate.
const FILLED: [string, Record<string, unknown>][] = [
  ["http", { url: "https://x.test/{{trigger.body.id}}", method: "POST", headers: { A: "b" }, body: { a: 1 } }],
  ["slack", { url: "{{secrets.SLACK}}", text: "hi" }],
  ["email", { to: "a@b.co, c@d.co", subject: "s", body: "b" }],
  ["github", { action: "create_issue", repo: "acme/web", title: "t", body: "b", labels: ["bug"] }],
  ["github", { action: "comment", repo: "acme/web", number: "7", body: "b" }],
  ["github", { action: "commit_status", repo: "acme/web", sha: "abc", state: "success", context: "c", description: "d", targetUrl: "https://x.test" }],
  ["ployd", { action: "deploy", projectId: "prj_1" }],
  ["ployd", { action: "rollback", environmentId: "env_1", releaseId: "rel_1" }],
  ["ployd", { action: "run_job", jobId: "job_1" }],
  ["filter", { condition: "trigger.body.n > 1" }],
  ["filter", { left: "{{trigger.body.a}}", op: "eq", right: "x" }],
  ["branch", { condition: "true", then: [{ id: "a", type: "slack", input: { url: "{{secrets.S}}", text: "t" } }], else: [{ id: "b", type: "transform", input: { expression: "1" } }] }],
  ["for_each", { items: [1, 2], steps: [{ id: "c", type: "http", input: { url: "https://x.test" } }] }],
  ["delay", { seconds: 5 }],
  ["transform", { expression: "trigger.body.x" }],
  ["javascript", { code: "return input.a;", input: { a: 1 } }],
];

describe("step forms against the server's input rules", () => {
  it("covers every step type", () => {
    expect([...new Set(FILLED.map(([t]) => t))].sort()).toEqual(Object.keys(FIELDS).sort());
  });

  it.each(FILLED)("%s %j: only form fields, and the saved body validates", (type, input) => {
    const keys = fieldsOf(type, input).map((f) => f.key);
    for (const k of Object.keys(input)) expect(keys, `${type}.${k} has no field`).toContain(k);
    // a leftover key (from another action, or an empty one) is dropped on save, nothing else is
    const saved = prune(clean({ id: "s1", type, input: { ...input, stale: "x", extra: "" } })) as { input: Record<string, unknown> };
    expect(saved.input).toEqual(input);
    expect(stepError({ id: "s1", type, input: saved.input })).toBeUndefined();
  });

  it.each(Object.keys(FIELDS))("%s: a blank step fails exactly where the form marks fields required", (type) => {
    const blank = blankStep(type, []);
    const missing = fieldsOf(type, blank.input).filter((f) => f.required && (blank.input?.[f.key] === undefined || (Array.isArray(blank.input[f.key]) && !(blank.input[f.key] as unknown[]).length)));
    const err = stepError(blank);
    if (type === "filter") expect(err).toContain("condition, or left, op and right"); // either-or, so no field is required alone
    else if (missing.length === 0) expect(err ?? "").not.toMatch(/is required/);
    else expect(err).toContain(`${missing[0].key} is required`);
  });
});

describe("Workflows list", () => {
  beforeEach(() => {
    replies.set("GET /teams/{team}/workflows", { items: [wf(), wf({ id: "wfl_2", name: "Nightly", enabled: false, trigger: { type: "cron", schedule: "0 3 * * *" }, secretNames: [] })] });
    replies.set("GET /workflows/{workflow}/runs", { items: [{ id: "r1", workflowId: "wfl_1", version: 2, status: "failed", triggerKind: "event", startedAt: "2026-12-01T00:00:00Z" }] });
  });

  it("shows name, enabled, trigger and last run, and toggles keeping the secrets", async () => {
    wrap(<Workflows />);
    const row = (await screen.findByText("Notify on failure")).closest("tr")!;
    expect(row.textContent).toContain("event: deploy.failed");
    expect(await within(row).findByText("failed")).toBeTruthy();
    expect(screen.getByText(/cron: 0 3 \* \* \* \(every day at 03:00\)/)).toBeTruthy();
    expect(screen.getByRole("link", { name: "New workflow" })).toBeTruthy();
    fireEvent.click(screen.getByLabelText("Enable Nightly"));
    await waitFor(() => expect(sent.some((s) => s.key === "PUT /workflows/{workflow}")).toBe(true));
    expect(sent.find((s) => s.key === "PUT /workflows/{workflow}")!.body).toMatchObject({ name: "Nightly", enabled: true });
    fireEvent.click(screen.getByLabelText("Enable Notify on failure"));
    await waitFor(() => expect(sent.filter((s) => s.key === "PUT /workflows/{workflow}")).toHaveLength(2));
    expect(sent.filter((s) => s.key === "PUT /workflows/{workflow}")[1].body).toMatchObject({ enabled: false, secrets: { SLACK: "" } });
  });

  it("offers no edit actions without workflows:edit", async () => {
    wrap(<Workflows />, ["view"]);
    await screen.findByText("Notify on failure");
    expect(screen.queryByRole("link", { name: "New workflow" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Delete" })).toBeNull();
    expect((screen.getByLabelText("Enable Nightly") as HTMLInputElement).disabled).toBe(true);
  });
});

describe("WorkflowForm", () => {
  it("adds and edits steps, nests steps in a for_each, reorders and saves the body", () => {
    const onSubmit = vi.fn();
    wrap(<WorkflowForm onSubmit={onSubmit} />);
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Fan out" } });
    fireEvent.change(screen.getByDisplayValue("I run it (manual)"), { target: { value: "cron" } });
    fireEvent.change(screen.getByPlaceholderText("*/30 * * * *"), { target: { value: "0 6 * * 5" } });
    expect(screen.getByText("Runs every Friday at 06:00.")).toBeTruthy();

    fireEvent.change(screen.getByLabelText("Workflow steps: step type"), { target: { value: "for_each" } });
    fireEvent.click(screen.getByRole("button", { name: "Add step" }));
    const loop = screen.getByRole("region", { name: /^Step for_each/ });
    fireEvent.change(within(loop).getByLabelText("Items"), { target: { value: "{{trigger.body.items}}" } });
    fireEvent.change(within(loop).getByLabelText("Steps: step type"), { target: { value: "slack" } });
    fireEvent.click(within(loop).getByRole("button", { name: "Add step" }));
    const inner = within(loop).getByRole("region", { name: /^Step slack/ });
    fireEvent.change(within(inner).getByLabelText("Text"), { target: { value: "item {{item}}" } });
    // flow steps cannot nest
    expect([...within(loop).getByLabelText("Steps: step type").querySelectorAll("option")].map((o) => o.textContent)).not.toContain("for_each");

    fireEvent.change(screen.getByLabelText("Workflow steps: step type"), { target: { value: "delay" } });
    fireEvent.click(screen.getAllByRole("button", { name: "Add step" }).at(-1)!); // the top-level one is last
    fireEvent.change(screen.getByLabelText("Seconds (at most 86400)"), { target: { value: "30" } });
    fireEvent.click(screen.getByRole("button", { name: /^Move delay\d+ up$/ }));

    fireEvent.click(screen.getByRole("button", { name: "Create workflow" }));
    const body = onSubmit.mock.calls[0][0];
    expect(body.name).toBe("Fan out");
    expect(body.trigger).toEqual({ type: "cron", schedule: "0 6 * * 5" });
    expect(body.steps.map((s: { type: string }) => s.type)).toEqual(["delay", "for_each"]);
    expect(body.steps[0].input).toEqual({ seconds: 30 });
    expect(body.steps[1].input).toMatchObject({ items: "{{trigger.body.items}}", steps: [{ type: "slack", input: { text: "item {{item}}" } }] });
  });

  it("edits a saved webhook workflow: shows the hook URL, keeps secrets write-only", () => {
    const onSubmit = vi.fn();
    wrap(<WorkflowForm existing={wf({ trigger: { type: "webhook", hmacSecret: "SLACK" } })} onSubmit={onSubmit} />);
    expect(screen.getByText(`${window.location.origin}/api/v1/hooks/wfl_1`)).toBeTruthy();
    const secret = screen.getByLabelText("Value of SLACK") as HTMLInputElement;
    expect(secret.value).toBe("");
    expect(secret.placeholder).toBe("unchanged");
    fireEvent.change(screen.getByLabelText("New secret name"), { target: { value: "TOKEN" } });
    fireEvent.click(screen.getByRole("button", { name: "Add secret" }));
    fireEvent.change(screen.getByLabelText("Value of TOKEN"), { target: { value: "s3" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(onSubmit.mock.calls[0][0]).toMatchObject({ trigger: { type: "webhook", hmacSecret: "SLACK" }, secrets: { SLACK: "", TOKEN: "s3" } });
  });

  it("shows the server's validation error inline", () => {
    wrap(<WorkflowForm existing={wf()} error={new ApiError(400, "bad_request", "step notify: slack needs a url")} onSubmit={() => {}} />);
    expect(screen.getByRole("alert").textContent).toBe("step notify: slack needs a url");
  });

  it("is read-only without workflows:edit", () => {
    wrap(<WorkflowForm existing={wf()} onSubmit={() => {}} />, ["view"]);
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect(screen.getByLabelText("Name").matches(":disabled")).toBe(true);
  });
});

describe("RunDetail", () => {
  it("lists each step's attempts with status, error and its redacted input and output", async () => {
    const run: WorkflowRun = {
      id: "r1",
      workflowId: "wfl_1",
      version: 2,
      status: "failed",
      triggerKind: "manual",
      error: "step notify failed",
      startedAt: "2026-12-01T00:00:00Z",
      finishedAt: "2026-12-01T00:00:09Z",
      attempts: [
        { step: "notify", attempt: 1, status: "failed", input: { url: "[redacted]" }, error: "503", startedAt: "2026-12-01T00:00:00Z" },
        { step: "notify", attempt: 2, status: "succeeded", input: { url: "[redacted]" }, output: { ok: true }, startedAt: "2026-12-01T00:00:05Z" },
      ],
    };
    replies.set("GET /workflow-runs/{workflowRun}", run);
    wrap(<RunDetail runId="r1" />);
    expect(await screen.findByText("step notify failed")).toBeTruthy();
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows.map((r) => r.getAttribute("data-step"))).toEqual(["notify", "notify"]);
    expect(rows[0].textContent).toContain("503");
    expect(rows[0].textContent).toContain("failed");
    expect(rows[1].textContent).toContain("succeeded");
    expect(rows[1].textContent).toContain("[redacted]");
  });
});
