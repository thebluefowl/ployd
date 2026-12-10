// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Custom domains (WP-17): add a hostname, see the two DNS records it needs
// (a CNAME, or an A record for an apex name, and the TXT ownership record)
// and where it stands: pending DNS → pending ownership → pending
// certificate → active. Ployd checks DNS every minute; "Check now" asks at
// once.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, type ReactNode, useState } from "react";

import { api, call, type Schemas } from "../api.ts";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { useCan } from "../permissions.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

export type Domain = Schemas["Domain"];

const STATE: Record<Domain["state"], { label: string; tone: string; hint: string }> = {
  pending_dns: { label: "Pending DNS", tone: "warn", hint: "Create the CNAME (or A) record below." },
  pending_ownership: { label: "Pending ownership", tone: "warn", hint: "The name points here; now add the TXT record." },
  pending_certificate: { label: "Verified", tone: "info", hint: "DNS checks out; the certificate is being issued." },
  active: { label: "Active", tone: "ok", hint: "Served over HTTPS." },
  error: { label: "Failed", tone: "bad", hint: "The records no longer check out: fix them and check again." },
};

export function DomainState({ state }: { state: Domain["state"] }) {
  const s = STATE[state];
  return (
    <span className={`pill pill-${s.tone}`} data-state={state} title={s.hint}>
      {s.label}
    </span>
  );
}

/** The records a domain needs, as a table to copy into a DNS provider. */
export function DnsInstructions({ domain }: { domain: Domain }) {
  const d = domain.dns;
  return (
    <div className="stack" aria-label={`DNS records for ${domain.hostname}`}>
      <div className="muted small">{STATE[domain.state].hint}</div>
      <table className="table">
        <thead>
          <tr>
            <th>Type</th>
            <th>Name</th>
            <th>Value</th>
          </tr>
        </thead>
        <tbody>
          <tr data-record="CNAME">
            <td className="mono">CNAME</td>
            <td className="mono">{domain.hostname}</td>
            <td className="mono">{d.target}</td>
          </tr>
          {(d.addresses ?? []).map((a) => (
            <tr key={a} data-record="A">
              <td className="mono">{a.includes(":") ? "AAAA" : "A"}</td>
              <td className="mono">{domain.hostname}</td>
              <td className="mono">
                {a} <span className="muted small">(instead of the CNAME, for an apex name)</span>
              </td>
            </tr>
          ))}
          <tr data-record="TXT">
            <td className="mono">TXT</td>
            <td className="mono">{d.ownershipRecord}</td>
            <td className="mono">{d.ownershipValue}</td>
          </tr>
        </tbody>
      </table>
      {domain.message && domain.state !== "active" && <div className="small muted">Last check: {domain.message}</div>}
    </div>
  );
}

export function Domains() {
  const p = useProjectContext();
  const can = useCan();
  const qc = useQueryClient();
  const key = ["domains", p.id];
  const [open, setOpen] = useState<string | undefined>();
  const list = useQuery({
    queryKey: key,
    queryFn: () => call<{ items: Domain[] }>(api.GET("/projects/{project}/domains", { params: { path: { project: p.id } } })),
    refetchInterval: 10_000,
  });
  const refresh = () => void qc.invalidateQueries({ queryKey: key });
  const verify = useMutation({
    mutationFn: (d: Domain) => call<Domain>(api.POST("/domains/{domain}/verify", { params: { path: { domain: d.id } } })),
    onSuccess: refresh,
  });
  const del = useMutation({
    mutationFn: (d: Domain) => call<unknown>(api.DELETE("/domains/{domain}", { params: { path: { domain: d.id } } })),
    onSuccess: refresh,
  });
  const admin = can("project:admin");

  return (
    <div className="stack">
      <div className="muted small">
        Serve the production environment on your own hostnames. Each one needs a CNAME to Ployd's gateway (or an A record for an apex name) and a TXT record proving this project owns it. Ployd checks DNS every minute, then issues a certificate and adds the name to the production route.
      </div>
      <section className="card" aria-label="Domains">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorNote error={list.error} />
        ) : list.data.items.length === 0 ? (
          <div className="pad muted">No custom domains yet.</div>
        ) : (
          <table className="table" aria-label="Domains">
            <thead>
              <tr>
                <th>Hostname</th>
                <th>State</th>
                <th>Last checked</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.data.items.map((d) => (
                <DomainRow key={d.id} domain={d} open={open === d.id} onToggle={() => setOpen(open === d.id ? undefined : d.id)}>
                  {admin && (
                    <>
                      <button className="btn btn-small" disabled={verify.isPending} onClick={() => verify.mutate(d)}>
                        Check now
                      </button>
                      <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Remove ${d.hostname}?`) && del.mutate(d)}>
                        Remove
                      </button>
                    </>
                  )}
                </DomainRow>
              ))}
            </tbody>
          </table>
        )}
        <ErrorNote error={verify.error ?? del.error} />
      </section>
      {admin && <AddDomain projectId={p.id} onSaved={(d) => (setOpen(d.id), refresh())} />}
    </div>
  );
}

function DomainRow({ domain, open, onToggle, children }: { domain: Domain; open: boolean; onToggle: () => void; children: ReactNode }) {
  return (
    <>
      <tr data-domain={domain.hostname}>
        <td>
          <button className="btn btn-link strong mono" aria-expanded={open} onClick={onToggle}>
            {domain.hostname}
          </button>
          {domain.state === "active" && (
            <a className="small" href={`https://${domain.hostname}/`} target="_blank" rel="noreferrer">
              {" "}
              open
            </a>
          )}
        </td>
        <td>
          <DomainState state={domain.state} />
        </td>
        <td className="small muted">{domain.lastCheckedAt ? ago(domain.lastCheckedAt) : "not yet"}</td>
        <td className="row gap">{children}</td>
      </tr>
      {open && (
        <tr>
          <td colSpan={4}>
            <DnsInstructions domain={domain} />
          </td>
        </tr>
      )}
    </>
  );
}

function AddDomain({ projectId, onSaved }: { projectId: string; onSaved: (d: Domain) => void }) {
  const [hostname, setHostname] = useState("");
  const add = useMutation({
    mutationFn: () => call<Domain>(api.POST("/projects/{project}/domains", { params: { path: { project: projectId } }, body: { hostname: hostname.trim().toLowerCase() } })),
    onSuccess: (d) => {
      setHostname("");
      onSaved(d);
    },
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    add.mutate();
  };
  return (
    <form className="card pad stack" aria-label="Add a domain" onSubmit={submit}>
      <div className="strong">Add a domain</div>
      <div className="row gap">
        <label>
          Hostname
          <input className="mono" value={hostname} onChange={(e) => setHostname(e.target.value)} placeholder="www.example.com" required />
        </label>
        <button className="btn btn-primary" type="submit" disabled={add.isPending}>
          Add domain
        </button>
      </div>
      <ErrorNote error={add.error} />
    </form>
  );
}
