// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useNavigate } from "react-router";

import { api, call, type Project, type Schemas } from "../api.ts";
import { useTeam } from "../App.tsx";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { useInstall } from "../hooks.ts";
import { PageHeader, teamCrumb } from "../components/PageHeader.tsx";

type Repo = Schemas["GithubRepository"];

export function slugOf(name: string): string {
  return name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 40)
    .replace(/-+$/, "");
}

export function NewProject() {
  const { me, teamId } = useTeam();
  const install = useInstall();
  const installations = useQuery({
    queryKey: ["github", "installations"],
    queryFn: () => call<{ items: Schemas["GithubInstallation"][]; installUrl: string }>(api.GET("/github/installations")),
  });
  const [installation, setInstallation] = useState<number | undefined>();
  const [search, setSearch] = useState("");
  const [repo, setRepo] = useState<Repo | undefined>();
  const current = installation ?? installations.data?.items[0]?.id;
  const repos = useQuery({
    queryKey: ["github", "repos", current, search],
    queryFn: () =>
      call<{ items: Repo[] }>(
        api.GET("/github/installations/{installation}/repositories", { params: { path: { installation: current! }, query: { q: search || undefined, limit: 50 } } }),
      ),
    enabled: current !== undefined,
  });

  return (
    <>
      <PageHeader crumbs={[...teamCrumb(me, teamId), { label: "Projects", to: "/" }, { label: "New project" }]} title="New project" />
      {installations.isPending ? (
        <Loading />
      ) : installations.error ? (
        <ErrorNote error={installations.error} />
      ) : (
        <div className="split">
          <section className="card" aria-label="Repositories">
            <div className="card-head">
              <h2>Import a GitHub repository</h2>
            </div>
            <div className="row gap pad">
              <select aria-label="GitHub account" value={current} onChange={(e) => (setInstallation(Number(e.target.value)), setRepo(undefined))}>
                {installations.data.items.map((i) => (
                  <option key={i.id} value={i.id}>
                    {i.account}
                  </option>
                ))}
              </select>
              <input type="search" placeholder="Search repositories" aria-label="Search repositories" value={search} onChange={(e) => setSearch(e.target.value)} className="grow" />
            </div>
            {repos.isPending ? (
              <Loading />
            ) : repos.error ? (
              <ErrorNote error={repos.error} />
            ) : (
              <ul className="list" aria-label="Repository list">
                {repos.data.items.length === 0 && <li className="muted">No repositories match.</li>}
                {repos.data.items.map((r) => (
                  <li key={r.id} className={repo?.id === r.id ? "selected" : ""}>
                    <span className="mono">
                      {r.owner}/{r.name}
                    </span>
                    {r.private && <span className="badge">private</span>}
                    <span className="spacer" />
                    <button className="btn" onClick={() => setRepo(r)} aria-label={`Import ${r.owner}/${r.name}`}>
                      Import
                    </button>
                  </li>
                ))}
              </ul>
            )}
            <div className="pad small muted">
              Missing a repository?{" "}
              <a href={installations.data.installUrl} target="_blank" rel="noreferrer">
                Install the Ployd GitHub App on another account
              </a>
              .
            </div>
          </section>
          {repo && current !== undefined && <ConfigureForm key={repo.id} teamId={teamId} repo={repo} installationId={current} mainDomain={install.data?.mainDomain} />}
        </div>
      )}
    </>
  );
}

function ConfigureForm({ teamId, repo, installationId, mainDomain }: { teamId: string; repo: Repo; installationId: number; mainDomain?: string }) {
  const nav = useNavigate();
  const qc = useQueryClient();
  const [name, setName] = useState(repo.name);
  const [branch, setBranch] = useState(repo.defaultBranch);
  const [root, setRoot] = useState(".");
  const create = useMutation({
    mutationFn: () =>
      call<Project>(
        api.POST("/teams/{team}/projects", {
          params: { path: { team: teamId } },
          body: { name, repo: { owner: repo.owner, name: repo.name, installationId }, productionBranch: branch, rootDirectory: root },
        }),
      ),
    onSuccess: (p) => {
      void qc.invalidateQueries({ queryKey: ["projects"] });
      void nav(`/projects/${p.id}`);
    },
  });
  const slug = slugOf(name);
  return (
    <section className="card" aria-label="Configure project">
      <div className="card-head">
        <h2>
          Configure <span className="mono">{repo.name}</span>
        </h2>
      </div>
      <form
        className="form pad"
        onSubmit={(e) => {
          e.preventDefault();
          create.mutate();
        }}
      >
        <label>
          Project name
          <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={100} />
        </label>
        {mainDomain && (
          <div className="small muted">
            Production URL: <span className="mono">https://{slug}.{mainDomain}</span>
          </div>
        )}
        <label>
          Production branch
          <input value={branch} onChange={(e) => setBranch(e.target.value)} required />
        </label>
        <label>
          Root directory
          <input value={root} onChange={(e) => setRoot(e.target.value)} className="mono" />
        </label>
        <p className="small muted">Build settings are detected from the repository, or read from ployd.toml when it has one.</p>
        <ErrorNote error={create.error} />
        <button className="btn btn-primary" type="submit" disabled={create.isPending}>
          {create.isPending ? "Creating…" : "Create and deploy"}
        </button>
      </form>
    </section>
  );
}
