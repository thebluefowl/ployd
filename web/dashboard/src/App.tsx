// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { createContext, useContext, useState } from "react";
import { Link, Navigate, Outlet, Route, Routes, useLocation } from "react-router";

import { api, ApiError, call, type Me } from "./api.ts";
import { ErrorNote, Loading } from "./components/ui.tsx";
import { AdminRoutes } from "./pages/admin/Admin.tsx";
import { BuildLog } from "./pages/BuildLog.tsx";
import { ProjectDatabases, TeamDatabases } from "./pages/Databases.tsx";
import { Deployments } from "./pages/Deployments.tsx";
import { Alerts } from "./pages/Alerts.tsx";
import { Domains } from "./pages/Domains.tsx";
import { EnvVars } from "./pages/EnvVars.tsx";
import { Import } from "./pages/Import.tsx";
import { Jobs } from "./pages/Jobs.tsx";
import { Login } from "./pages/Login.tsx";
import { Logs, Metrics } from "./pages/Observability.tsx";
import { NewProject } from "./pages/NewProject.tsx";
import { ProjectLayout } from "./pages/ProjectLayout.tsx";
import { Projects } from "./pages/Projects.tsx";
import { Settings } from "./pages/Settings.tsx";
import { Team } from "./pages/Team.tsx";
import { Usage } from "./pages/Usage.tsx";
import { Tokens } from "./pages/Tokens.tsx";
import { WorkflowBuilder } from "./pages/WorkflowBuilder.tsx";
import { WorkflowRuns, Workflows } from "./pages/Workflows.tsx";
import { PermissionsProvider, permissionsFor } from "./permissions.tsx";

export function App() {
  return (
    <Routes>
      <Route path="/login" element={<Login />} />
      <Route element={<Shell />}>
        <Route index element={<Projects />} />
        <Route path="new" element={<NewProject />} />
        <Route path="team" element={<Team />} />
        <Route path="usage" element={<Usage />} />
        <Route path="tokens" element={<Tokens />} />
        <Route path="databases" element={<TeamDatabases />} />
        <Route path="workflows" element={<Workflows />} />
        <Route path="workflows/new" element={<WorkflowBuilder />} />
        <Route path="workflows/:workflowId" element={<WorkflowBuilder />} />
        <Route path="workflows/:workflowId/runs" element={<WorkflowRuns />} />
        <Route path="projects/:projectId" element={<ProjectLayout />}>
          <Route index element={<Deployments />} />
          <Route path="builds/:buildId" element={<BuildLog />} />
          <Route path="env" element={<EnvVars />} />
          <Route path="jobs" element={<Jobs />} />
          <Route path="domains" element={<Domains />} />
          <Route path="databases" element={<ProjectDatabases />} />
          <Route path="logs" element={<Logs />} />
          <Route path="metrics" element={<Metrics />} />
          <Route path="alerts" element={<Alerts />} />
          <Route path="import" element={<Import />} />
          <Route path="settings" element={<Settings />} />
        </Route>
        <Route path="admin/*" element={<AdminRoutes />} />
      </Route>
    </Routes>
  );
}

export function useMe() {
  return useQuery({ queryKey: ["me"], queryFn: () => call<Me>(api.GET("/me")), staleTime: 60_000 });
}

interface TeamCtx {
  me: Me;
  teamId: string;
  setTeamId: (id: string) => void;
}
const TeamContext = createContext<TeamCtx | null>(null);

export function useTeam(): TeamCtx {
  const t = useContext(TeamContext);
  if (!t) throw new Error("useTeam outside Shell");
  return t;
}

const TEAM_KEY = "ployd.team";

function Shell() {
  const me = useMe();
  const loc = useLocation();
  const qc = useQueryClient();
  const [logoutError, setLogoutError] = useState<unknown>();
  const [picked, setPicked] = useState(() => localStorage.getItem(TEAM_KEY) ?? "");
  if (me.isPending) return <Loading />;
  if (me.error instanceof ApiError && me.error.status === 401) {
    return <Navigate to={`/login?next=${encodeURIComponent(loc.pathname + loc.search)}`} replace />;
  }
  if (me.error || !me.data) return <div className="note note-bad pad">Cannot reach the Ployd API: {String(me.error)}</div>;
  const data = me.data;
  const teamId = data.memberships.some((m) => m.team.id === picked) ? picked : (data.memberships[0]?.team.id ?? "");
  const setTeamId = (id: string) => {
    localStorage.setItem(TEAM_KEY, id);
    setPicked(id);
  };
  const logout = async () => {
    setLogoutError(undefined);
    try {
      await call<unknown>(api.POST("/auth/logout"));
    } catch (e) {
      setLogoutError(e);
      return;
    }
    qc.clear();
    window.location.assign("/login");
  };
  return (
    <TeamContext.Provider value={{ me: data, teamId, setTeamId }}>
      <PermissionsProvider permissions={permissionsFor(data, teamId)}>
        <header className="topbar">
          <Link to="/" className="brand">
            Ployd
          </Link>
          {data.memberships.length > 0 && (
            <select aria-label="Team" value={teamId} onChange={(e) => setTeamId(e.target.value)}>
              {data.memberships.map((m) => (
                <option key={m.team.id} value={m.team.id}>
                  {m.team.name}
                </option>
              ))}
            </select>
          )}
          <Link to="/team">Team</Link>
          <Link to="/usage">Usage</Link>
          <Link to="/tokens">Tokens</Link>
          <Link to="/databases">Databases</Link>
          <Link to="/workflows">Workflows</Link>
          <span className="spacer" />
          {data.platformAdmin && (
            <Link to="/admin" className="btn btn-ghost">
              Admin
            </Link>
          )}
          <span className="muted">{data.user.githubLogin ?? data.user.name}</span>
          <button className="btn btn-ghost" onClick={logout}>
            Sign out
          </button>
        </header>
        <ErrorNote error={logoutError} />
        <main className="page">
          <Outlet />
        </main>
      </PermissionsProvider>
    </TeamContext.Provider>
  );
}
