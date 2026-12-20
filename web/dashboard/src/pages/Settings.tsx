// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";

import { api, call, type Project, type Schemas } from "../api.ts";
import { RadioGroup } from "../components/RadioGroup.tsx";
import { ErrorNote, Loading, RepoBadge } from "../components/ui.tsx";
import { useEnvironments, useInstall, useRelease } from "../hooks.ts";
import { useCan } from "../permissions.tsx";
import { useProjectContext } from "./ProjectLayout.tsx";

type PreviewMode = Schemas["PreviewMode"];

interface Route {
  source: string;
  destination: string;
}
interface Redirect extends Route {
  status?: number;
}
interface Header {
  source: string;
  cache?: string;
  values?: Record<string, string>;
}
export interface RepoConfig {
  build?: { framework?: string; command?: string; output?: string; install?: string; root?: string; node?: string };
  spa?: { fallback?: string | false };
  routes?: Route[];
  redirects?: Redirect[];
  headers?: Header[];
}

export function Settings() {
  const p = useProjectContext();
  const envs = useEnvironments(p.id);
  const prod = envs.data?.items.find((e) => e.kind === "production");
  const release = useRelease(prod?.currentReleaseId);
  const config = release.data?.resolvedConfig as RepoConfig | undefined;
  return (
    <div className="stack">
      <SettingsForm key={p.id} project={p} />
      {envs.isPending || (prod?.currentReleaseId && release.isPending) ? (
        <Loading />
      ) : (
        <>
          <BuildSettings project={p} config={config} />
          <Routing project={p} config={config} />
          <Caching project={p} config={config} />
        </>
      )}
    </div>
  );
}

function SettingsForm({ project: p }: { project: Project }) {
  const can = useCan();
  const qc = useQueryClient();
  const install = useInstall();
  const [name, setName] = useState(p.name);
  const [branch, setBranch] = useState(p.productionBranch);
  const [root, setRoot] = useState(p.rootDirectory);
  const [mode, setMode] = useState<PreviewMode>(p.preview.mode);
  const [previewBranch, setPreviewBranch] = useState(p.preview.branch ?? "");
  const [protectPreviews, setProtectPreviews] = useState(p.protection.previews);
  const [protectProduction, setProtectProduction] = useState(p.protection.production);
  const [runtimePublicEnv, setRuntimePublicEnv] = useState(p.runtimePublicEnv);
  const [githubWriteAccess, setGithubWriteAccess] = useState(p.githubWriteAccess ?? false);
  const [saved, setSaved] = useState(false);
  const rootFromRepo = p.definedInRepo.includes("build.root");
  const editable = can("project:admin");
  const save = useMutation({
    mutationFn: () =>
      call<Project>(
        api.PATCH("/projects/{project}", {
          params: { path: { project: p.id } },
          body: {
            name,
            productionBranch: branch,
            ...(rootFromRepo ? {} : { rootDirectory: root }),
            preview: mode === "branch" ? { mode, branch: previewBranch } : { mode },
            protection: { previews: protectPreviews, production: protectProduction },
            runtimePublicEnv,
            githubWriteAccess,
          },
        }),
      ),
    onSuccess: (np) => {
      qc.setQueryData(["project", p.id], np);
      void qc.invalidateQueries({ queryKey: ["projects"] });
      setSaved(true);
    },
  });
  const domain = install.data?.previewDomain ?? install.data?.mainDomain ?? "<domain>";
  const protect = (
    <label className="check">
      <input type="checkbox" checked={protectPreviews} onChange={(e) => setProtectPreviews(e.target.checked)} /> Require team sign-in to open previews (share links still work)
    </label>
  );
  return (
    <form
      className="stack"
      onSubmit={(e) => {
        e.preventDefault();
        setSaved(false);
        save.mutate();
      }}
    >
      <fieldset className="card plain" disabled={!editable}>
        <div className="card-head">
          <h2>General</h2>
        </div>
        <div className="form pad">
          <label>
            Project name
            <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={100} />
          </label>
          <label>
            Production branch
            <input className="mono" value={branch} onChange={(e) => setBranch(e.target.value)} required />
          </label>
          <label>
            <span>
              Root directory {rootFromRepo && <RepoBadge />}
            </span>
            <input className="mono" value={root} onChange={(e) => setRoot(e.target.value)} readOnly={rootFromRepo} />
          </label>
        </div>
      </fieldset>

      <fieldset className="card plain" disabled={!editable}>
        <div className="card-head">
          <h2>Previews and access</h2>
        </div>
        <div className="form pad">
          <RadioGroup<PreviewMode>
            name="preview-mode"
            label="Preview environments"
            value={mode}
            onChange={setMode}
            options={[
              { value: "none", label: "None", description: "No previews. Only the production branch deploys." },
              {
                value: "pr",
                label: "Every pull request",
                description: (
                  <>
                    Each pull request gets its own URL, e.g. <span className="mono">{p.slug}-pr-42.{domain}</span>.
                  </>
                ),
                nested: protect,
              },
              {
                value: "branch",
                label: "One branch",
                description: "A single long-lived preview that follows one branch, such as staging.",
                nested: (
                  <>
                    <label>
                      Branch
                      <input className="mono" value={previewBranch} onChange={(e) => setPreviewBranch(e.target.value)} required placeholder="staging" />
                    </label>
                    {protect}
                  </>
                ),
              },
            ]}
          />
          <label className="check">
            <input type="checkbox" checked={protectProduction} onChange={(e) => setProtectProduction(e.target.checked)} /> Require team sign-in for production too
          </label>
          <label className="check">
            <input type="checkbox" checked={runtimePublicEnv} onChange={(e) => setRuntimePublicEnv(e.target.checked)} /> Serve Public (runtime) variables to browsers at{" "}
            <span className="mono">/__ployd/env.js</span>
          </label>
          <label className="check">
            <input type="checkbox" checked={githubWriteAccess} onChange={(e) => setGithubWriteAccess(e.target.checked)} /> Let Ployd open pull requests in the repository (the Vercel import; needs the GitHub App's Contents and Pull requests write permissions)
          </label>
        </div>
      </fieldset>
      <ErrorNote error={save.error} />
      {editable && (
        <div className="row gap">
          <button className="btn btn-primary" type="submit" disabled={save.isPending}>
            Save settings
          </button>
          {saved && <span className="muted small">Saved.</span>}
        </div>
      )}
    </form>
  );
}

function ReadOnlyCard({ title, fromRepo, children }: { title: string; fromRepo: boolean; children: ReactNode }) {
  return (
    <section className="card" aria-label={title}>
      <div className="card-head">
        <h2>{title}</h2>
        {fromRepo && <RepoBadge />}
      </div>
      {children}
    </section>
  );
}

const notYet = <div className="pad muted">Shown after the first deploy: it comes from the ployd.toml of the deployed commit.</div>;

function BuildSettings({ project: p, config }: { project: Project; config?: RepoConfig }) {
  const fromRepo = ["build.framework", "build.command", "build.output", "build.install", "build.node"].some((k) => p.definedInRepo.includes(k));
  const b = config?.build ?? {};
  return (
    <ReadOnlyCard title="Build" fromRepo={fromRepo}>
      <dl className="facts pad">
        <dt>Framework</dt>
        <dd>{b.framework ?? p.framework ?? "detected"}</dd>
        <dt>Build command</dt>
        <dd className="mono">{b.command ?? "the build script"}</dd>
        <dt>Output directory</dt>
        <dd className="mono">{b.output ?? "detected"}</dd>
        <dt>Node.js</dt>
        <dd>{b.node ?? p.nodeVersion ?? "default"}</dd>
      </dl>
    </ReadOnlyCard>
  );
}

function Routing({ project: p, config }: { project: Project; config?: RepoConfig }) {
  const fromRepo = ["routes", "redirects", "spa.fallback"].some((k) => p.definedInRepo.includes(k));
  return (
    <ReadOnlyCard title="Routing" fromRepo={fromRepo}>
      {!config ? (
        notYet
      ) : (
        <>
          <dl className="facts pad">
            <dt>SPA fallback</dt>
            <dd className="mono">{config.spa?.fallback === false ? "off" : (config.spa?.fallback ?? "/index.html")}</dd>
          </dl>
          <h3 className="subhead">Rewrites</h3>
          <RuleTable rows={(config.routes ?? []).map((r) => [r.source, r.destination])} head={["Source", "Destination"]} empty="No rewrites." />
          <h3 className="subhead">Redirects</h3>
          <RuleTable rows={(config.redirects ?? []).map((r) => [r.source, r.destination, String(r.status ?? 308)])} head={["Source", "Destination", "Status"]} empty="No redirects." />
        </>
      )}
      <p className="pad small muted">Routing is read from ployd.toml at the deployed commit. Change it there and push.</p>
    </ReadOnlyCard>
  );
}

function Caching({ project: p, config }: { project: Project; config?: RepoConfig }) {
  const fromRepo = p.definedInRepo.includes("headers");
  return (
    <ReadOnlyCard title="Caching and headers" fromRepo={fromRepo}>
      {!config ? (
        notYet
      ) : (
        <RuleTable
          rows={(config.headers ?? []).map((h) => [
            h.source,
            h.cache ?? "default",
            Object.entries(h.values ?? {})
              .map(([k, v]) => `${k}: ${v}`)
              .join("; ") || "—",
          ])}
          head={["Path", "Cache-Control", "Other headers"]}
          empty="No header rules. Hashed assets are cached for a year and index.html is revalidated by default."
        />
      )}
    </ReadOnlyCard>
  );
}

function RuleTable({ head, rows, empty }: { head: string[]; rows: string[][]; empty: string }) {
  if (rows.length === 0) return <div className="pad muted small">{empty}</div>;
  return (
    <table className="table">
      <thead>
        <tr>
          {head.map((h) => (
            <th key={h}>{h}</th>
          ))}
        </tr>
      </thead>
      <tbody>
        {rows.map((r, i) => (
          <tr key={i}>
            {r.map((c, j) => (
              <td key={j} className="mono">
                {c}
              </td>
            ))}
          </tr>
        ))}
      </tbody>
    </table>
  );
}
