// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import { api, call, type Schemas } from "../../api.ts";
import { ErrorNote, Loading } from "../../components/ui.tsx";
import { useInstall } from "../../hooks.ts";
import { QUOTA_FIELDS, quotaFromForm, quotaToForm, RETENTION_FIELDS, splitList } from "./quota.ts";

type InstallSettings = Schemas["InstallSettings"];
type InstallSettingsUpdate = Schemas["InstallSettingsUpdate"];

export function AdminSettings() {
  const install = useInstall();
  const qc = useQueryClient();
  const save = useMutation({
    mutationFn: (body: InstallSettingsUpdate) => call<InstallSettings>(api.PATCH("/install", { body })),
    onSuccess: (data) => qc.setQueryData(["install"], data),
  });
  if (install.isPending) return <Loading />;
  if (!install.data) return <ErrorNote error={install.error} />;
  return <SettingsForm key={JSON.stringify(install.data)} settings={install.data} onSave={(b) => save.mutate(b)} saving={save.isPending} error={save.error} saved={save.isSuccess} />;
}

interface FormProps {
  settings: InstallSettings;
  onSave: (body: InstallSettingsUpdate) => void;
  saving?: boolean;
  error?: unknown;
  saved?: boolean;
}

/** The install settings form; it sends only valid values. */
export function SettingsForm({ settings: s, onSave, saving, error, saved }: FormProps) {
  const [mainDomain, setMainDomain] = useState(s.mainDomain ?? "");
  const [previewDomain, setPreviewDomain] = useState(s.previewDomain ?? "");
  const [maxPreviews, setMaxPreviews] = useState(String(s.maxPreviews));
  const [idle, setIdle] = useState(String(s.previewIdleMinutes));
  const [whenFull, setWhenFull] = useState(s.previewWhenFull ?? "sleep_lru");
  const [orgs, setOrgs] = useState((s.signIn.githubOrganizations ?? []).join(", "));
  const [groups, setGroups] = useState((s.signIn.oidcGroups ?? []).join(", "));
  const [emails, setEmails] = useState((s.signIn.invitedEmails ?? []).join(", "));
  const [quota, setQuota] = useState(quotaToForm(s.teamQuota));
  const [retention, setRetention] = useState<Record<string, string>>(
    Object.fromEntries(RETENTION_FIELDS.map((f) => [f.key, s.retention?.[f.key] === undefined ? "" : String(s.retention[f.key])])),
  );
  const [problems, setProblems] = useState<string[]>([]);

  const submit = () => {
    const errs: string[] = [];
    const { quota: teamQuota, errors } = quotaFromForm(quota);
    errs.push(...errors);
    const ret: Record<string, number> = {};
    for (const f of RETENTION_FIELDS) {
      const raw = retention[f.key]?.trim();
      if (!raw) continue;
      const n = Number(raw);
      if (!Number.isInteger(n) || n < 1 || n > 3650) errs.push(`${f.label} retention must be 1..3650 days`);
      else ret[f.key] = n;
    }
    const mp = Number(maxPreviews);
    if (!Number.isInteger(mp) || mp < 0) errs.push("Preview cap must be a whole number");
    const im = Number(idle);
    if (!Number.isInteger(im) || im < 1) errs.push("Idle minutes must be at least 1");
    setProblems(errs);
    if (errs.length) return;
    onSave({
      mainDomain: mainDomain.trim(),
      previewDomain: previewDomain.trim(),
      maxPreviews: mp,
      previewIdleMinutes: im,
      previewWhenFull: whenFull,
      signIn: { githubOrganizations: splitList(orgs), oidcGroups: splitList(groups), invitedEmails: splitList(emails) },
      teamQuota,
      retention: ret,
    });
  };

  return (
    <form
      className="stack"
      onSubmit={(e) => {
        e.preventDefault();
        submit();
      }}
    >
      <section className="card">
        <div className="card-head strong">Domains</div>
        <div className="form pad">
          <label>
            Main domain
            <input value={mainDomain} onChange={(e) => setMainDomain(e.target.value)} placeholder="apps.acme.com" />
          </label>
          <label>
            Preview domain
            <input value={previewDomain} onChange={(e) => setPreviewDomain(e.target.value)} placeholder="acme-preview.com" />
            <span className="muted small">Previews live here so they cannot set cookies on production hostnames.</span>
          </label>
        </div>
      </section>
      <section className="card">
        <div className="card-head strong">Previews</div>
        <div className="form pad">
          <label>
            Preview cap (running server-app previews, install-wide)
            <input inputMode="numeric" value={maxPreviews} onChange={(e) => setMaxPreviews(e.target.value)} />
          </label>
          <label>
            Sleep after idle minutes
            <input inputMode="numeric" value={idle} onChange={(e) => setIdle(e.target.value)} />
          </label>
          <label>
            When the cap is full
            <select value={whenFull} onChange={(e) => setWhenFull(e.target.value as typeof whenFull)}>
              <option value="sleep_lru">Sleep the least recently used idle preview</option>
              <option value="queue">Queue the new preview</option>
            </select>
          </label>
        </div>
      </section>
      <section className="card">
        <div className="card-head strong">Sign-in (SSO)</div>
        <div className="form pad">
          <span className="muted small">Who may sign in. An account matching none of these is refused.</span>
          <label>
            GitHub organisations
            <input value={orgs} onChange={(e) => setOrgs(e.target.value)} placeholder="acme, acme-labs" />
          </label>
          <label>
            OIDC groups
            <input value={groups} onChange={(e) => setGroups(e.target.value)} placeholder="engineering" />
          </label>
          <label>
            Invited emails
            <input value={emails} onChange={(e) => setEmails(e.target.value)} placeholder="contractor@example.com" />
          </label>
        </div>
      </section>
      <section className="card">
        <div className="card-head strong">Default team quota</div>
        <div className="form pad">
          <span className="muted small">Every team namespace gets this ResourceQuota and LimitRange unless the team has its own (Teams tab).</span>
          {QUOTA_FIELDS.map((f) => (
            <label key={f.key}>
              {f.label}
              <input aria-label={f.label} value={quota[f.key]} placeholder={f.hint} onChange={(e) => setQuota({ ...quota, [f.key]: e.target.value })} />
            </label>
          ))}
        </div>
      </section>
      <section className="card">
        <div className="card-head strong">Retention (days)</div>
        <div className="form pad">
          {RETENTION_FIELDS.map((f) => (
            <label key={f.key}>
              {f.label}
              <input aria-label={`${f.label} retention`} inputMode="numeric" value={retention[f.key]} onChange={(e) => setRetention({ ...retention, [f.key]: e.target.value })} />
            </label>
          ))}
        </div>
      </section>
      {problems.length > 0 && (
        <div className="note note-bad" role="alert">
          {problems.map((p) => (
            <div key={p}>{p}</div>
          ))}
        </div>
      )}
      <ErrorNote error={error} />
      <div className="row gap end">
        {saved && <span className="muted">Saved</span>}
        <button className="btn btn-primary" type="submit" disabled={saving}>
          Save settings
        </button>
      </div>
    </form>
  );
}
