// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useQuery } from "@tanstack/react-query";
import { Link } from "react-router";

import { api, call, type Project } from "../api.ts";
import { useTeam } from "../App.tsx";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { useCan } from "../permissions.tsx";

export function Projects() {
  const { teamId } = useTeam();
  const can = useCan();
  const q = useQuery({
    queryKey: ["projects", teamId],
    queryFn: () => call<{ items: Project[] }>(api.GET("/teams/{team}/projects", { params: { path: { team: teamId }, query: { limit: 200 } } })),
    enabled: !!teamId,
  });
  return (
    <>
      <div className="page-head">
        <h1>Projects</h1>
        {can("project:create") && (
          <Link className="btn btn-primary" to="/new">
            New project
          </Link>
        )}
      </div>
      {q.isPending ? (
        <Loading />
      ) : q.error ? (
        <ErrorNote error={q.error} />
      ) : q.data.items.length === 0 ? (
        <div className="card empty">No projects yet. Connect a GitHub repository to deploy your first app.</div>
      ) : (
        <table className="table" aria-label="Projects">
          <thead>
            <tr>
              <th>Name</th>
              <th>Repository</th>
              <th>Production</th>
              <th>Framework</th>
              <th>Created</th>
            </tr>
          </thead>
          <tbody>
            {q.data.items.map((p) => (
              <tr key={p.id}>
                <td>
                  <Link to={`/projects/${p.id}`} className="strong">
                    {p.name}
                  </Link>
                  {p.autoDeployPaused && <span className="badge badge-warn">auto-deploy paused</span>}
                </td>
                <td className="mono">
                  {p.repo.owner}/{p.repo.name}
                </td>
                <td>
                  <a href={p.productionUrl} target="_blank" rel="noreferrer">
                    {p.productionUrl.replace(/^https?:\/\//, "")}
                  </a>
                </td>
                <td>{p.framework ?? "—"}</td>
                <td className="muted">{ago(p.createdAt)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}
