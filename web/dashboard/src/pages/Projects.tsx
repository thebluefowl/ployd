// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { Link } from "react-router";

import type { Project } from "../api.ts";
import { useProjects, useTeam } from "../App.tsx";
import { Badge } from "../components/Badge.tsx";
import { buttonClass } from "../components/Button.tsx";
import { EmptyState } from "../components/EmptyState.tsx";
import { IconPlus, IconUpload } from "../components/icons.tsx";
import { PageHeader, teamCrumb } from "../components/PageHeader.tsx";
import { type Column, Table } from "../components/Table.tsx";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { useCan } from "../permissions.tsx";

const columns: Column<Project>[] = [
  {
    header: "Name",
    cell: (p) => (
      <>
        <Link to={`/projects/${p.id}`} className="strong">
          {p.name}
        </Link>
        {p.autoDeployPaused && <Badge tone="warn">auto-deploy paused</Badge>}
      </>
    ),
  },
  { header: "Repository", className: "mono", cell: (p) => `${p.repo.owner}/${p.repo.name}` },
  {
    header: "Production",
    cell: (p) => (
      <a href={p.productionUrl} target="_blank" rel="noreferrer" className="mono">
        {p.productionUrl.replace(/^https?:\/\//, "")}
      </a>
    ),
  },
  { header: "Framework", cell: (p) => p.framework ?? "—" },
  { header: "Created", align: "right", className: "muted", cell: (p) => ago(p.createdAt) },
];

export function Projects() {
  const { me, teamId } = useTeam();
  const can = useCan();
  const q = useProjects(teamId);
  const newProject = can("project:create") && (
    <Link className={buttonClass("primary", "small")} to="/new">
      <IconPlus />
      New project
    </Link>
  );
  const has = !!q.data && q.data.items.length > 0;
  return (
    <>
      <PageHeader crumbs={[...teamCrumb(me, teamId), { label: "Projects" }]} actions={has ? newProject : undefined} />
      {q.isPending ? (
        <Loading />
      ) : q.error ? (
        <ErrorNote error={q.error} />
      ) : (
        <Table
          label="Projects"
          columns={columns}
          rows={q.data.items}
          rowKey={(p) => p.id}
          empty={
            <EmptyState icon={<IconUpload />} title="Deploy your first project" actions={newProject}>
              Nothing is deployed in this team yet. Connect a GitHub repository and it will be live in a few minutes.
            </EmptyState>
          }
        />
      )}
    </>
  );
}
