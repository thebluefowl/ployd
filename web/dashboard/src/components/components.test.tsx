// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";

import type { Environment, Project, Release } from "../api.ts";
import { RollbackDialog } from "../pages/Deployments.tsx";
import { RadioGroup } from "./RadioGroup.tsx";
import { Dialog, RepoBadge } from "./ui.tsx";

const wrap = (ui: ReactNode) => render(<QueryClientProvider client={new QueryClient()}>{ui}</QueryClientProvider>);

const project = { id: "prj_1", productionBranch: "main" } as Project;
const release = { id: "rel_01jf3vc12b4c6d8e0abc123", commitSha: "9f3c2a1b4d5e6f708192a3b4c5d6e7f809a1b2c3", envChanged: true } as Release;
const env = (kind: Environment["kind"]) => ({ id: "env_1", kind, hostname: kind === "production" ? "web.apps.acme.com" : "web-pr-42.apps.acme.com" }) as Environment;

describe("RollbackDialog", () => {
  it("says env values stay and auto-deploy pauses, for production", () => {
    wrap(<RollbackDialog project={project} env={env("production")} target={release} onClose={() => {}} />);
    const d = screen.getByRole("dialog");
    expect(d.textContent).toContain("Environment variables keep their current values");
    expect(d.textContent).toContain("it will run with today's values");
    expect(d.textContent).toContain("Auto-deploy will be paused");
    expect(d.textContent).toContain("9f3c2a1");
  });

  it("does not mention pausing for a preview", () => {
    wrap(<RollbackDialog project={project} env={env("preview")} target={{ ...release, envChanged: false }} onClose={() => {}} />);
    const d = screen.getByRole("dialog");
    expect(d.textContent).not.toContain("Auto-deploy will be paused");
    expect(d.textContent).not.toContain("today's values");
  });

  it("closes on Cancel", () => {
    const onClose = vi.fn();
    wrap(<RollbackDialog project={project} env={env("production")} target={release} onClose={onClose} />);
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(onClose).toHaveBeenCalled();
  });
});

describe("RadioGroup", () => {
  it("shows nested controls inside the selected option only", () => {
    const onChange = vi.fn();
    const { rerender } = render(
      <RadioGroup
        name="m"
        label="Mode"
        value="a"
        onChange={onChange}
        options={[
          { value: "a", label: "A" },
          { value: "b", label: "B", nested: <input aria-label="nested-b" /> },
        ]}
      />,
    );
    expect(screen.queryByLabelText("nested-b")).toBeNull();
    fireEvent.click(screen.getByRole("radio", { name: "B" }));
    expect(onChange).toHaveBeenCalledWith("b");
    rerender(
      <RadioGroup
        name="m"
        label="Mode"
        value="b"
        onChange={onChange}
        options={[
          { value: "a", label: "A" },
          { value: "b", label: "B", nested: <input aria-label="nested-b" /> },
        ]}
      />,
    );
    const nested = screen.getByLabelText("nested-b");
    expect(nested.closest(".radio-item")?.textContent).toContain("B");
  });
});

it("RepoBadge reads Defined in ployd.toml", () => {
  render(<RepoBadge />);
  expect(screen.getByText("Defined in ployd.toml")).toBeTruthy();
});

describe("Dialog", () => {
  it("traps Tab, does not re-focus on a new onClose, and restores focus on close", () => {
    const opener = document.createElement("button");
    document.body.append(opener);
    opener.focus();
    const ui = (onClose: () => void) => (
      <Dialog title="T" onClose={onClose}>
        <input aria-label="a" />
        <button>last</button>
      </Dialog>
    );
    const { rerender, unmount } = render(ui(() => {}));
    screen.getByLabelText("a").focus();
    rerender(ui(() => {}));
    expect(document.activeElement).toBe(screen.getByLabelText("a"));
    screen.getByText("last").focus();
    fireEvent.keyDown(window, { key: "Tab" });
    expect(document.activeElement).toBe(screen.getByLabelText("a"));
    unmount();
    expect(document.activeElement).toBe(opener);
  });
});
