// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { describe, expect, it } from "vitest";

import type { Schemas } from "../api.ts";
import { QueuedBuilds, UsageBar } from "./Usage.tsx";

const item = (over: Partial<Schemas["UsageItem"]>): Schemas["UsageItem"] => ({ key: "build_minutes", label: "Build minutes", unit: "minutes", warning: false, ...over });

describe("UsageBar", () => {
  it("shows used against the limit and warns from 80%", () => {
    render(<UsageBar item={item({ used: 96, limit: 120, percent: 80, warning: true })} />);
    expect(screen.getByText(/96 of 120 minutes/)).toBeTruthy();
    expect(screen.getByText("80% used")).toBeTruthy();
    expect(screen.getByRole("progressbar", { name: "Build minutes" }).getAttribute("aria-valuenow")).toBe("80");
  });

  it("says Limit reached at 100% and caps the bar", () => {
    render(<UsageBar item={item({ used: 130, limit: 120, percent: 108, warning: true })} />);
    expect(screen.getByText("Limit reached")).toBeTruthy();
    expect(screen.getByRole("progressbar").getAttribute("aria-valuenow")).toBe("100");
  });

  it("gives the reason when a metric is unavailable and draws no bar", () => {
    render(<UsageBar item={item({ key: "cpu_hours", label: "CPU hours", unavailableReason: "needs Prometheus" })} />);
    expect(screen.getByText(/Not available: needs Prometheus/)).toBeTruthy();
    expect(screen.queryByRole("progressbar")).toBeNull();
  });
});

describe("QueuedBuilds", () => {
  it("lists why each build waits", () => {
    const b: Schemas["Build"] = { id: "bld_1", projectId: "prj_1", commitSha: "a".repeat(40), branch: "main", status: "queued", trigger: "push", createdAt: "2026-12-18T10:00:00Z", queueReason: "build-minute limit reached (120 of 120 minutes used this month)" };
    render(
      <MemoryRouter>
        <QueuedBuilds builds={[b]} />
      </MemoryRouter>,
    );
    expect(screen.getByText(/build-minute limit reached/)).toBeTruthy();
    expect(screen.getByText("aaaaaaa").getAttribute("href")).toBe("/projects/prj_1/builds/bld_1");
  });

  it("says when nothing waits", () => {
    render(<QueuedBuilds builds={[]} />);
    expect(screen.getByText("No builds are waiting.")).toBeTruthy();
  });
});
