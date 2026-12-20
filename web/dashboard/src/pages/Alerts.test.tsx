// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { RuleFormView, type RuleForm, validateRule } from "./Alerts.tsx";

const ok: RuleForm = { name: "High errors", series: "error_rate", op: "gt", threshold: "0.05", forSeconds: "60", severity: "warning", channelIds: [], enabled: true };

describe("validateRule", () => {
  it("accepts a complete rule, zero and negative thresholds", () => {
    expect(validateRule(ok)).toEqual({});
    expect(validateRule({ ...ok, threshold: "0", forSeconds: "0" })).toEqual({});
    expect(validateRule({ ...ok, threshold: "-1", forSeconds: "86400" })).toEqual({});
  });

  it.each([
    [{ name: "  " }, "name"],
    [{ name: "x".repeat(101) }, "name"],
    [{ threshold: "" }, "threshold"],
    [{ threshold: "abc" }, "threshold"],
    [{ forSeconds: "1.5" }, "forSeconds"],
    [{ forSeconds: "-1" }, "forSeconds"],
    [{ forSeconds: "86401" }, "forSeconds"],
    [{ channelIds: Array.from({ length: 21 }, (_, i) => `c${i}`) }, "channelIds"],
  ] as [Partial<RuleForm>, string][])("rejects %j", (over, field) => {
    expect(Object.keys(validateRule({ ...ok, ...over }))).toEqual([field]);
  });
});

describe("RuleFormView", () => {
  const channels = [{ id: "ch_1", teamId: "t", name: "oncall", kind: "email" as const, target: "a@b.c", createdAt: "2026-12-08T10:00:00Z" }];

  it("shows errors and sends nothing while invalid", () => {
    const onSubmit = vi.fn();
    render(<RuleFormView channels={channels} onSubmit={onSubmit} />);
    fireEvent.click(screen.getByRole("button", { name: "Add rule" }));
    expect(screen.getAllByRole("alert").map((a) => a.textContent)).toEqual(["Name is required.", "Threshold must be a number."]);
    expect(onSubmit).not.toHaveBeenCalled();
  });

  it("sends the typed body", () => {
    const onSubmit = vi.fn();
    render(<RuleFormView channels={channels} onSubmit={onSubmit} />);
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Slow" } });
    fireEvent.change(screen.getByLabelText("Series"), { target: { value: "latency_p95" } });
    fireEvent.change(screen.getByLabelText("Threshold"), { target: { value: "0.5" } });
    fireEvent.click(screen.getByLabelText(/oncall/));
    fireEvent.click(screen.getByRole("button", { name: "Add rule" }));
    expect(onSubmit).toHaveBeenCalledWith({ name: "Slow", series: "latency_p95", op: "gt", threshold: 0.5, forSeconds: 60, severity: "warning", channelIds: ["ch_1"], enabled: true });
  });
});
