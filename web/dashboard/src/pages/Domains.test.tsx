// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { type Domain, DnsInstructions, DomainState } from "./Domains.tsx";

const domain: Domain = {
  id: "dom_1",
  projectId: "prj_1",
  environmentId: "env_1",
  hostname: "www.acme.com",
  state: "pending_dns",
  dns: { target: "cname.apps.example.com", ownershipRecord: "_ployd-challenge.www.acme.com", ownershipValue: "ployd-abc", addresses: ["203.0.113.7", "2001:db8::7"] },
};

describe("DnsInstructions", () => {
  it("lists the CNAME, the A/AAAA alternatives and the TXT ownership record", () => {
    const { container } = render(<DnsInstructions domain={domain} />);
    const cname = container.querySelector('[data-record="CNAME"]');
    expect(cname?.textContent).toContain("cname.apps.example.com");
    const a = [...container.querySelectorAll('[data-record="A"]')].map((r) => r.textContent);
    expect(a[0]).toContain("203.0.113.7");
    expect(a[1]).toContain("AAAA");
    const txt = container.querySelector('[data-record="TXT"]');
    expect(txt?.textContent).toContain("_ployd-challenge.www.acme.com");
    expect(txt?.textContent).toContain("ployd-abc");
  });

  it("shows no A rows when the install names no addresses, and the failure message", () => {
    const { container } = render(<DnsInstructions domain={{ ...domain, state: "error", message: "no TXT record", dns: { ...domain.dns, addresses: undefined } }} />);
    expect(container.querySelectorAll('[data-record="A"]')).toHaveLength(0);
    expect(container.textContent).toContain("no TXT record");
  });
});

describe("DomainState", () => {
  it.each([
    ["pending_dns", "Pending DNS"],
    ["pending_ownership", "Pending ownership"],
    ["pending_certificate", "Verified"],
    ["active", "Active"],
    ["error", "Failed"],
  ] as const)("labels %s as %s", (state, label) => {
    render(<DomainState state={state} />);
    expect(screen.getByText(label).getAttribute("data-state")).toBe(state);
  });
});
