// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api.ts";
import { formatValue, MetricCard } from "./Observability.tsx";

const res = (status: number, body: unknown) => Promise.resolve({ data: status < 300 ? body : undefined, error: status < 300 ? undefined : { error: { code: "x", message: "m" } }, response: { ok: status < 300, status, statusText: "" } });

function mockSeries(by: Record<string, () => Promise<unknown>>) {
  vi.spyOn(api, "GET").mockImplementation(((_: string, init: { params: { query: { series: string } } }) => by[init.params.query.series]!()) as never);
}
const show = (series: ("latency_p50" | "latency_p95" | "cpu")[]) =>
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MetricCard envId="env_1" title="Card" series={series} seconds={3600} />
    </QueryClientProvider>,
  );

afterEach(() => vi.restoreAllMocks());

describe("MetricCard", () => {
  it("explains a series the install cannot answer (501)", async () => {
    mockSeries({ latency_p50: () => res(501, null) });
    show(["latency_p50"]);
    await waitFor(() => expect(screen.getByRole("status").textContent).toMatch(/Not available without Prometheus/));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("shows the single point of observability off as the current value", async () => {
    mockSeries({ cpu: () => res(200, { series: "cpu", unit: "cores", source: "metrics-server", current: true, points: [{ at: "2026-12-08T10:00:00Z", value: 0.25 }] }) });
    show(["cpu"]);
    await waitFor(() => expect(screen.getByText(/Current value only/)).toBeTruthy());
    expect(screen.getByText("0.250 cores")).toBeTruthy();
  });

  it("charts what it has when only one of two series is unavailable", async () => {
    mockSeries({
      latency_p50: () => res(200, { series: "latency_p50", unit: "s", source: "prometheus", current: false, points: [{ at: "2026-12-08T10:00:00Z", value: 0.1 }, { at: "2026-12-08T10:01:00Z", value: 0.2 }] }),
      latency_p95: () => res(501, null),
    });
    show(["latency_p50", "latency_p95"]);
    await waitFor(() => expect(screen.getByRole("img").getAttribute("aria-label")).toMatch(/latency_p50 now 200 ms/));
  });
});

describe("formatValue", () => {
  it("uses the unit of the series", () => {
    expect(formatValue("error_rate", 0.025)).toBe("2.5%");
    expect(formatValue("memory", 64 * 2 ** 20)).toBe("64 MiB");
    expect(formatValue("latency_p95", 0.12)).toBe("120 ms");
  });
});
