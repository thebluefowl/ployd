// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { NavLink, Outlet, useOutletContext, useParams } from "react-router";

import type { Project } from "../api.ts";
import { useTeam } from "../App.tsx";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { useProject } from "../hooks.ts";
import { PermissionsProvider, permissionsFor } from "../permissions.tsx";
import { PageHeader, teamCrumb } from "../components/PageHeader.tsx";

export function useProjectContext(): Project {
  return useOutletContext<Project>();
}

export function ProjectLayout() {
  const { projectId = "" } = useParams();
  const { me } = useTeam();
  const q = useProject(projectId);
  if (q.isPending) return <Loading />;
  if (q.error) return <ErrorNote error={q.error} />;
  const p = q.data;
  return (
    <PermissionsProvider permissions={permissionsFor(me, p.teamId, p.id)}>
      <PageHeader
        crumbs={[...teamCrumb(me, p.teamId), { label: "Projects", to: "/" }, { label: p.name }]}
        title={p.name}
        description={
          <span className="small muted">
            <span className="mono">
              {p.repo.owner}/{p.repo.name}
            </span>{" "}
            · {p.framework ?? "detecting"} · branch <span className="mono">{p.productionBranch}</span>
          </span>
        }
      />
      <nav className="tabs" aria-label="Project">
        <NavLink to={`/projects/${p.id}`} end>
          Deployments
        </NavLink>
        <NavLink to={`/projects/${p.id}/env`}>Environment variables</NavLink>
        <NavLink to={`/projects/${p.id}/jobs`}>Jobs</NavLink>
        <NavLink to={`/projects/${p.id}/domains`}>Domains</NavLink>
        <NavLink to={`/projects/${p.id}/databases`}>Databases</NavLink>
        <NavLink to={`/projects/${p.id}/logs`}>Logs</NavLink>
        <NavLink to={`/projects/${p.id}/metrics`}>Metrics</NavLink>
        <NavLink to={`/projects/${p.id}/alerts`}>Alerts</NavLink>
        <NavLink to={`/projects/${p.id}/import`}>Import</NavLink>
        <NavLink to={`/projects/${p.id}/settings`}>Settings</NavLink>
      </nav>
      <Outlet context={p} />
    </PermissionsProvider>
  );
}
