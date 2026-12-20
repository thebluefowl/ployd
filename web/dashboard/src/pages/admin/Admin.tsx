// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The platform admin area (WP-18 c, main.md "Platform admin"): install
// settings, users and their teams, teams and their quotas, and the
// platform admin list, read-only (it is set in PloydConfig
// spec.platformAdmins with Helm or kubectl, never here).
import { NavLink, Outlet, Route, Routes } from "react-router";

import { useMe } from "../../App.tsx";
import { Loading } from "../../components/ui.tsx";
import { AdminAudit } from "./AdminAudit.tsx";
import { AdminSettings } from "./AdminSettings.tsx";
import { AdminAdmins, AdminTeams, AdminUsers } from "./AdminLists.tsx";
import { PageHeader } from "../../components/PageHeader.tsx";

export function AdminRoutes() {
  return (
    <Routes>
      <Route element={<AdminLayout />}>
        <Route index element={<AdminSettings />} />
        <Route path="users" element={<AdminUsers />} />
        <Route path="teams" element={<AdminTeams />} />
        <Route path="admins" element={<AdminAdmins />} />
        <Route path="audit" element={<AdminAudit />} />
      </Route>
    </Routes>
  );
}

function AdminLayout() {
  const me = useMe();
  if (me.isPending) return <Loading />;
  if (!me.data?.platformAdmin) {
    return <div className="note note-warn">The admin area is for platform admins only.</div>;
  }
  return (
    <div className="stack">
      <PageHeader
        crumbs={[{ label: "Platform" }, { label: "Control plane" }]}
        title="Control plane"
        description="Settings for this whole Ployd install. Only platform admins see this area."
      />
      <nav className="tabs" aria-label="Admin">
        <NavLink to="/admin" end>
          Settings
        </NavLink>
        <NavLink to="/admin/users">Users</NavLink>
        <NavLink to="/admin/teams">Teams</NavLink>
        <NavLink to="/admin/admins">Platform admins</NavLink>
        <NavLink to="/admin/audit">Audit log</NavLink>
      </nav>
      <Outlet />
    </div>
  );
}
