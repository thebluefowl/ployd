// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router";

import { api, call, type EnvKind, type Schemas } from "../api.ts";
import { RadioGroup } from "../components/RadioGroup.tsx";
import { ErrorNote } from "../components/ui.tsx";
import { scopeLabel } from "../format.ts";
import { useCan } from "../permissions.tsx";
import { kindOptions } from "./EnvVars.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

type Preview = Schemas["VercelImportPreview"];

function download(name: string, text: string) {
  const url = URL.createObjectURL(new Blob([text], { type: "application/toml" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  URL.revokeObjectURL(url);
}

/** One-step migration from Vercel (WP-26): vercel.json and .env become ployd.toml and env vars. */
export function Import() {
  const p = useProjectContext();
  const can = useCan();
  const [fromRepo, setFromRepo] = useState(true);
  const [vercelJson, setVercelJson] = useState("");
  const [packageJson, setPackageJson] = useState("");
  const [dotenv, setDotenv] = useState("");
  const [scope, setScope] = useState<"production" | "preview">("production");
  const [kind, setKind] = useState<EnvKind>("runtime");
  const [notice, setNotice] = useState("");
  const input = { fromRepo, ...(vercelJson ? { vercelJson } : {}), ...(packageJson ? { packageJson } : {}), ...(dotenv ? { dotenv } : {}) };
  const path = { params: { path: { project: p.id } } };

  const preview = useMutation({ mutationFn: () => call<Preview>(api.POST("/projects/{project}/import/vercel/preview", { ...path, body: input })) });
  const env = useMutation({
    mutationFn: () => call<{ created: string[]; updated: string[]; skipped: string[]; warnings: string[] }>(api.POST("/projects/{project}/import/vercel/env-vars", { ...path, body: { dotenv, scope, kind } })),
    onSuccess: (r) => setNotice(`Env vars: ${r.created.length} created, ${r.skipped.length} already set and left as they were, ${r.warnings.length} skipped.`),
  });
  const pr = useMutation({ mutationFn: () => call<{ number: number; url: string }>(api.POST("/projects/{project}/import/vercel/pull-request", { ...path, body: input })) });

  if (!can("project:admin")) return <div className="muted">Importing needs the project admin permission.</div>;
  const out = preview.data;
  return (
    <div className="stack">
      <section className="card" aria-label="Source">
        <div className="card-head">
          <h2>Import from Vercel</h2>
        </div>
        <form
          className="form pad"
          onSubmit={(e) => {
            e.preventDefault();
            setNotice("");
            preview.mutate();
          }}
        >
          <label className="check">
            <input type="checkbox" checked={fromRepo} onChange={(e) => setFromRepo(e.target.checked)} /> Read vercel.json and package.json from <span className="mono">{p.productionBranch}</span>
          </label>
          <label>
            vercel.json <span className="muted small">{fromRepo ? "(optional: replaces the repository's)" : ""}</span>
            <textarea className="mono" rows={5} value={vercelJson} onChange={(e) => setVercelJson(e.target.value)} required={!fromRepo} />
          </label>
          <label>
            package.json <span className="muted small">(optional: detects the framework)</span>
            <textarea className="mono" rows={3} value={packageJson} onChange={(e) => setPackageJson(e.target.value)} />
          </label>
          <label>
            .env <span className="muted small">(from `vercel env pull`; values are sealed and never shown)</span>
            <textarea className="mono" rows={4} value={dotenv} onChange={(e) => setDotenv(e.target.value)} placeholder={"KEY=value"} />
          </label>
          <ErrorNote error={preview.error} />
          <div>
            <button className="btn btn-primary" type="submit" disabled={preview.isPending}>
              Preview
            </button>
          </div>
        </form>
      </section>
      {out && (
        <>
          {out.warnings.length > 0 && (
            <section className="note note-warn" aria-label="Warnings">
              <strong>Not imported</strong>
              <ul>
                {out.warnings.map((w) => (
                  <li key={w}>{w}</li>
                ))}
              </ul>
            </section>
          )}
          <section className="card" aria-label="ployd.toml">
            <div className="card-head">
              <h2>ployd.toml</h2>
            </div>
            {out.current !== undefined && (
              <div className="pad">
                <div className="muted small">The repository's ployd.toml is replaced by this one:</div>
                <pre className="mono" aria-label="Current ployd.toml">
                  {out.current}
                </pre>
              </div>
            )}
            <pre className="mono pad" aria-label="Converted ployd.toml">
              {out.ploydToml}
            </pre>
            <div className="row gap pad">
              <button className="btn" onClick={() => download("ployd.toml", out.ploydToml)}>
                Download ployd.toml
              </button>
              <button className="btn btn-primary" disabled={pr.isPending || !p.githubWriteAccess || pr.isSuccess} onClick={() => pr.mutate()}>
                Open PR
              </button>
              {!p.githubWriteAccess && (
                <span className="muted small">
                  Turn on GitHub write access in <Link to={`/projects/${p.id}/settings`}>Settings</Link> to open a pull request.
                </span>
              )}
            </div>
            <ErrorNote error={pr.error} />
            {pr.data && (
              <div className="note note-info pad" role="status">
                Opened <a href={pr.data.url}>pull request #{pr.data.number}</a>. Merge it to deploy with this ployd.toml.
              </div>
            )}
          </section>
          {dotenv && (
            <section className="card" aria-label="Env vars">
              <div className="card-head">
                <h2>Environment variables</h2>
              </div>
              <div className="pad stack">
                <div>
                  <span className="mono">{out.envKeys.join(", ") || "none"}</span>
                  {out.skippedEnvKeys.length > 0 && (
                    <div className="muted small">
                      Skipped Vercel system variables: <span className="mono">{out.skippedEnvKeys.join(", ")}</span>
                    </div>
                  )}
                </div>
                <div className="segmented" role="group" aria-label="Scope">
                  {(["production", "preview"] as const).map((s) => (
                    <button key={s} type="button" className={s === scope ? "on" : ""} aria-pressed={s === scope} onClick={() => setScope(s)}>
                      {scopeLabel(s)}
                    </button>
                  ))}
                </div>
                <RadioGroup name="import-env-kind" label="Kind for every key" value={kind} onChange={setKind} options={kindOptions(p)} />
                <ErrorNote error={env.error} />
                <div>
                  <button className="btn btn-primary" disabled={env.isPending || out.envKeys.length === 0} onClick={() => env.mutate()}>
                    Create env vars
                  </button>
                </div>
              </div>
            </section>
          )}
          {notice && (
            <div className="note note-info" role="status">
              {notice}
            </div>
          )}
        </>
      )}
    </div>
  );
}
