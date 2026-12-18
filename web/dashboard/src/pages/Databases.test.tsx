// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { describe, expect, it } from "vitest";

import { PermissionsProvider } from "../permissions.tsx";
import { CheckState, type DbConnection, defaultEnvVar, LinkForm, tokenEnvVar } from "./Databases.tsx";

const conn = (over: Partial<DbConnection>): DbConnection => ({
  id: "dbc_1",
  teamId: "team_1",
  name: "main",
  engine: "postgres",
  tlsMode: "require",
  host: "db.example.com:5432",
  check: { state: "ok" },
  createdAt: "2026-12-18T09:00:00Z",
  updatedAt: "2026-12-18T09:00:00Z",
  ...over,
});

function wrap(perms: string[], children: ReactNode) {
  return (
    <QueryClientProvider client={new QueryClient()}>
      <PermissionsProvider permissions={perms}>{children}</PermissionsProvider>
    </QueryClientProvider>
  );
}

describe("variable names", () => {
  it("defaults by engine and derives the REST token variable", () => {
    expect(defaultEnvVar("postgres")).toBe("DATABASE_URL");
    expect(defaultEnvVar("mongodb")).toBe("MONGODB_URI");
    expect(defaultEnvVar("redis_rest")).toBe("UPSTASH_REDIS_REST_URL");
    expect(tokenEnvVar("UPSTASH_REDIS_REST_URL")).toBe("UPSTASH_REDIS_REST_TOKEN");
    expect(tokenEnvVar("KV")).toBe("KV_TOKEN");
  });
});

describe("CheckState", () => {
  it.each([
    ["pending", "Testing…"],
    ["ok", "Reachable"],
    ["failed", "Unreachable"],
  ] as const)("labels %s as %s", (state, label) => {
    render(<CheckState check={{ state, message: "db.example.com:5432 reachable" }} />);
    expect(screen.getByText(label).getAttribute("data-check")).toBe(state);
  });
});

describe("LinkForm", () => {
  it("previews the variables a Redis REST link sets", () => {
    render(wrap(["view", "secrets:production", "secrets:preview"], <LinkForm projectId="prj_1" connections={[conn({}), conn({ id: "dbc_2", name: "kv", engine: "redis_rest" })]} onSaved={() => {}} />));
    fireEvent.change(screen.getByLabelText("Connection"), { target: { value: "dbc_2" } });
    expect(screen.getByTestId("link-preview").textContent).toContain("UPSTASH_REDIS_REST_URL and UPSTASH_REDIS_REST_TOKEN in production");
  });

  it("offers only the scopes the role may change", () => {
    render(wrap(["view", "secrets:preview"], <LinkForm projectId="prj_1" connections={[conn({})]} onSaved={() => {}} />));
    const scopes = [...(screen.getByLabelText("Scope") as HTMLSelectElement).options].map((o) => o.value);
    expect(scopes).toEqual(["preview", "branch"]);
  });

  it("points to the team page when the team has no connection", () => {
    render(wrap(["view", "secrets:preview"], <LinkForm projectId="prj_1" connections={[]} onSaved={() => {}} />));
    expect(screen.getByText(/no database connections yet/)).toBeTruthy();
  });
});
