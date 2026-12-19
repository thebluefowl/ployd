// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router";

import { api, call, type EnvKind, type EnvVar, type Project } from "../api.ts";
import { RadioGroup } from "../components/RadioGroup.tsx";
import { RevealDialog } from "../components/RevealDialog.tsx";
import { Dialog, ErrorNote, Loading } from "../components/ui.tsx";
import { ago, KIND_LABEL, scopeLabel } from "../format.ts";
import { envPermission, useCan } from "../permissions.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

const SCOPES = ["production", "preview"] as const;
type Scope = (typeof SCOPES)[number];

export function kindOptions(p: Project) {
  return [
    { value: "build" as EnvKind, label: "Build", description: "Available while building only. Frameworks compile VITE_* and NEXT_PUBLIC_* names into browser code." },
    { value: "runtime" as EnvKind, label: "Runtime", description: "In the running app's environment. Never sent to browsers." },
    {
      value: "runtime_public" as EnvKind,
      label: "Public",
      description: "Runtime, and also served to browsers at /__ployd/env.js. Do not put secrets here.",
      nested: !p.runtimePublicEnv ? (
        <span className="warn-text small">
          Runtime public env is off for this project, so browsers will not get it until it is turned on in <Link to={`/projects/${p.id}/settings`}>Settings</Link>.
        </span>
      ) : undefined,
    },
  ];
}

export function EnvVars() {
  const p = useProjectContext();
  const can = useCan();
  const [scope, setScope] = useState<Scope>("production");
  const [editing, setEditing] = useState<EnvVar | undefined>();
  const [notice, setNotice] = useState("");
  const qc = useQueryClient();
  const key = ["env-vars", p.id, scope];
  const list = useQuery({
    queryKey: key,
    queryFn: () => call<{ items: EnvVar[]; missing: string[] }>(api.GET("/projects/{project}/env-vars", { params: { path: { project: p.id }, query: { scope } } })),
  });
  const del = useMutation({
    mutationFn: (v: EnvVar) => call<unknown>(api.DELETE("/env-vars/{envVar}", { params: { path: { envVar: v.id } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["env-vars", p.id] }),
  });
  const writable = can(envPermission("secrets", scope));
  const saved = (v: EnvVar) => {
    void qc.invalidateQueries({ queryKey: ["env-vars", p.id] });
    setNotice(v.kind === "build" ? `${v.key} saved. Build variables apply from the next build: redeploy to use it.` : `${v.key} saved. It applies from the next deploy.`);
  };

  return (
    <div className="stack">
      <div className="row gap">
        <div className="segmented" role="group" aria-label="Scope">
          {SCOPES.map((s) => (
            <button key={s} className={s === scope ? "on" : ""} aria-pressed={s === scope} onClick={() => setScope(s)}>
              {scopeLabel(s)}
            </button>
          ))}
        </div>
        <span className="muted small">{scope === "preview" ? "Used by every preview environment." : "Used by the production environment."}</span>
      </div>
      {notice && (
        <div className="note note-info" role="status">
          {notice}
        </div>
      )}
      {list.data && list.data.missing.length > 0 && (
        <div className="note note-warn">
          <strong>.env.example expects</strong> <span className="mono">{list.data.missing.join(", ")}</span>, which no scope sets.
        </div>
      )}
      <section className="card" aria-label="Variables">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorNote error={list.error} />
        ) : list.data.items.length === 0 ? (
          <div className="pad muted">No variables in this scope.</div>
        ) : (
          <table className="table" aria-label="Environment variables">
            <thead>
              <tr>
                <th>Key</th>
                <th>Kind</th>
                <th>Value</th>
                <th>Updated</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.data.items.map((v) => (
                <EnvRow key={v.id} v={v} onEdit={() => setEditing(v)} onDelete={() => del.mutate(v)} />
              ))}
            </tbody>
          </table>
        )}
        <ErrorNote error={del.error} />
      </section>
      {writable ? (
        <>
          <AddVar project={p} scope={scope} onSaved={saved} />
          <ImportVars project={p} scope={scope} onDone={(n) => (void qc.invalidateQueries({ queryKey: ["env-vars", p.id] }), setNotice(n))} />
        </>
      ) : (
        <div className="muted small">You can read this scope's variables but not change them.</div>
      )}
      {editing && <EditVar project={p} v={editing} onClose={() => setEditing(undefined)} onSaved={(v) => (saved(v), setEditing(undefined))} />}
    </div>
  );
}

function EnvRow({ v, onEdit, onDelete }: { v: EnvVar; onEdit: () => void; onDelete: () => void }) {
  const can = useCan();
  // Secret values are never shown: reading one is a break-glass action
  // with a reason (WP-18e). Values that reach the browser are public.
  const value = v.value;
  const [revealing, setRevealing] = useState(false);
  return (
    <tr data-key={v.key}>
      <td className="mono strong">{v.key}</td>
      <td>
        <span className={`badge badge-kind-${v.kind}`}>{KIND_LABEL[v.kind]}</span>
        {v.reachesBrowser && (
          <span className="badge badge-warn" title="This value can end up in code sent to browsers">
            reaches browser
          </span>
        )}
      </td>
      <td className="mono">{value !== undefined ? value : <span className="muted">••••••••</span>}</td>
      <td className="muted">{ago(v.updatedAt)}</td>
      <td className="actions">
        {can(envPermission("secrets", v.scope)) && (
          <>
            {value === undefined && (
              <button className="btn btn-small" onClick={() => setRevealing(true)}>
                Reveal
              </button>
            )}
            {revealing && <RevealDialog v={v} onClose={() => setRevealing(false)} />}
            <button className="btn btn-small" onClick={onEdit}>
              Edit
            </button>
            <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Delete ${v.key} from ${scopeLabel(v.scope)}?`) && onDelete()}>
              Delete
            </button>
          </>
        )}
      </td>
    </tr>
  );
}

function AddVar({ project, scope, onSaved }: { project: Project; scope: Scope; onSaved: (v: EnvVar) => void }) {
  const [key, setKey] = useState("");
  const [value, setValue] = useState("");
  const [kind, setKind] = useState<EnvKind>("runtime");
  const add = useMutation({
    mutationFn: () => call<EnvVar>(api.POST("/projects/{project}/env-vars", { params: { path: { project: project.id } }, body: { key, value, kind, scope } })),
    onSuccess: (v) => {
      setKey("");
      setValue("");
      onSaved(v);
    },
  });
  return (
    <section className="card" aria-label="Add variable">
      <div className="card-head">
        <h2>Add a variable to {scopeLabel(scope).toLowerCase()}</h2>
      </div>
      <form
        className="form pad"
        onSubmit={(e) => {
          e.preventDefault();
          add.mutate();
        }}
      >
        <div className="row gap">
          <label className="grow">
            Key
            <input className="mono" value={key} onChange={(e) => setKey(e.target.value)} pattern="[A-Za-z_][A-Za-z0-9_]*" required placeholder="API_URL" />
          </label>
          <label className="grow2">
            Value
            <input className="mono" value={value} onChange={(e) => setValue(e.target.value)} required />
          </label>
        </div>
        <RadioGroup name="kind" label="Kind" value={kind} onChange={setKind} options={kindOptions(project)} />
        <ErrorNote error={add.error} />
        <div>
          <button className="btn btn-primary" type="submit" disabled={add.isPending}>
            Add variable
          </button>
        </div>
      </form>
    </section>
  );
}

export function EditVar({ project, v, onClose, onSaved }: { project: Project; v: EnvVar; onClose: () => void; onSaved: (v: EnvVar) => void }) {
  const [value, setValue] = useState("");
  const [kind, setKind] = useState<EnvKind>(v.kind);
  const save = useMutation({
    mutationFn: () => call<EnvVar>(api.PATCH("/env-vars/{envVar}", { params: { path: { envVar: v.id } }, body: { ...(value ? { value } : {}), kind } })),
    onSuccess: onSaved,
  });
  // An existing secret must not become browser-visible without a value typed now.
  const needsValue = kind === "runtime_public" && v.kind !== "runtime_public" && !value;
  return (
    <Dialog title={`Edit ${v.key}`} onClose={onClose}>
      <form
        className="form"
        onSubmit={(e) => {
          e.preventDefault();
          save.mutate();
        }}
      >
        <label>
          New value <span className="muted small">(leave empty to keep the current one)</span>
          <input className="mono" value={value} onChange={(e) => setValue(e.target.value)} />
        </label>
        <RadioGroup name="edit-kind" label="Kind" value={kind} onChange={setKind} options={kindOptions(project)} />
        {needsValue && (
          <div className="note note-warn" role="alert">
            Making this variable Public sends its value to browsers. Enter the value to publish it; the current secret is not reused.
          </div>
        )}
        <ErrorNote error={save.error} />
        <div className="row gap end">
          <button type="button" className="btn" onClick={onClose}>
            Cancel
          </button>
          <button className="btn btn-primary" type="submit" disabled={save.isPending || needsValue}>
            Save
          </button>
        </div>
      </form>
    </Dialog>
  );
}

function ImportVars({ project, scope, onDone }: { project: Project; scope: Scope; onDone: (notice: string) => void }) {
  const [open, setOpen] = useState(false);
  const [dotenv, setDotenv] = useState("");
  const [kind, setKind] = useState<EnvKind>("runtime");
  const [overwrite, setOverwrite] = useState(false);
  const run = useMutation({
    mutationFn: () =>
      call<{ created: string[]; updated: string[]; skipped: string[] }>(
        api.POST("/projects/{project}/env-vars/import", { params: { path: { project: project.id } }, body: { dotenv, scope, kind, overwrite } }),
      ),
    onSuccess: (r) => {
      setDotenv("");
      setOpen(false);
      onDone(`Imported: ${r.created.length} created, ${r.updated.length} updated, ${r.skipped.length} left as they were.`);
    },
  });
  if (!open)
    return (
      <div>
        <button className="btn" onClick={() => setOpen(true)}>
          Import a .env file
        </button>
      </div>
    );
  return (
    <section className="card" aria-label="Import variables">
      <div className="card-head">
        <h2>Import into {scopeLabel(scope).toLowerCase()}</h2>
      </div>
      <form
        className="form pad"
        onSubmit={(e) => {
          e.preventDefault();
          run.mutate();
        }}
      >
        <textarea className="mono" rows={6} value={dotenv} onChange={(e) => setDotenv(e.target.value)} placeholder={"KEY=value\nOTHER=value"} aria-label=".env contents" required />
        <RadioGroup name="import-kind" label="Kind for every key" value={kind} onChange={setKind} options={kindOptions(project)} />
        <label className="check">
          <input type="checkbox" checked={overwrite} onChange={(e) => setOverwrite(e.target.checked)} /> Overwrite keys that already exist
        </label>
        <ErrorNote error={run.error} />
        <div className="row gap">
          <button className="btn btn-primary" type="submit" disabled={run.isPending}>
            Import
          </button>
          <button type="button" className="btn" onClick={() => setOpen(false)}>
            Cancel
          </button>
        </div>
      </form>
    </section>
  );
}
