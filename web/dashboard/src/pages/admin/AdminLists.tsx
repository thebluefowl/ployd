// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import { api, call, type Schemas } from "../../api.ts";
import { Dialog, ErrorNote, Loading } from "../../components/ui.tsx";
import { useInstall } from "../../hooks.ts";
import { QUOTA_FIELDS, quotaFromForm, quotaToForm, type TeamQuota } from "./quota.ts";

type AdminUser = Schemas["AdminUser"];
type Team = Schemas["Team"];

export function AdminUsers() {
  const users = useQuery({ queryKey: ["admin-users"], queryFn: () => call<Schemas["AdminUserList"]>(api.GET("/users", { params: { query: { limit: 200 } } })) });
  if (users.isPending) return <Loading />;
  if (!users.data) return <ErrorNote error={users.error} />;
  return <UsersTable users={users.data.items} />;
}

/** Every user and their teams (user-to-team mapping). */
export function UsersTable({ users }: { users: AdminUser[] }) {
  return (
    <section className="card">
      <div className="card-head strong">Users</div>
      {users.length === 0 ? (
        <div className="empty">Nobody has signed in yet.</div>
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th>Name</th>
              <th>Email / GitHub</th>
              <th>Teams</th>
            </tr>
          </thead>
          <tbody>
            {users.map((u) => (
              <tr key={u.user.id}>
                <td>
                  {u.user.name}
                  {u.platformAdmin && <span className="badge badge-warn">Platform admin</span>}
                </td>
                <td className="muted">{[u.user.email, u.user.githubLogin && `@${u.user.githubLogin}`].filter(Boolean).join(" · ")}</td>
                <td>
                  {u.teams.length === 0 ? (
                    <span className="muted">No team</span>
                  ) : (
                    u.teams.map((t) => (
                      <span key={t.team.id} className="badge td-badge" title={t.projectIds.length ? `Limited to ${t.projectIds.length} project(s)` : "Every project"}>
                        {t.team.slug}: {t.roleName}
                        {t.projectIds.length > 0 && ` (${t.projectIds.length} project${t.projectIds.length > 1 ? "s" : ""})`}
                      </span>
                    ))
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}

export function AdminTeams() {
  const teams = useQuery({ queryKey: ["admin-teams"], queryFn: () => call<Schemas["TeamList"]>(api.GET("/teams", { params: { query: { limit: 200 } } })) });
  const install = useInstall();
  const [editing, setEditing] = useState<Team | null>(null);
  if (teams.isPending) return <Loading />;
  if (!teams.data) return <ErrorNote error={teams.error} />;
  return (
    <>
      <TeamsTable teams={teams.data.items} defaults={install.data?.teamQuota} onEdit={setEditing} />
      {editing && <QuotaDialog team={editing} defaults={install.data?.teamQuota} onClose={() => setEditing(null)} />}
    </>
  );
}

/** Teams, their namespaces and quota overrides. */
export function TeamsTable({ teams, defaults, onEdit }: { teams: Team[]; defaults?: TeamQuota; onEdit: (t: Team) => void }) {
  const summary = (q?: TeamQuota) => {
    const eff = { ...defaults, ...q };
    return `${eff.cpu ?? "?"} CPU · ${eff.memory ?? "?"} memory · ${eff.pods ?? "?"} pods`;
  };
  return (
    <section className="card">
      <div className="card-head strong">Teams</div>
      <table className="table">
        <thead>
          <tr>
            <th>Team</th>
            <th>Namespace</th>
            <th>Quota</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {teams.map((t) => (
            <tr key={t.id}>
              <td>
                {t.name} <span className="muted mono">{t.slug}</span>
              </td>
              <td className="mono">{t.namespace}</td>
              <td>
                {summary(t.quota)}
                {t.quota && Object.keys(t.quota).length > 0 ? <span className="badge">Own quota</span> : <span className="badge">Default</span>}
              </td>
              <td className="actions">
                <button className="btn btn-small" onClick={() => onEdit(t)}>
                  Edit quota
                </button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  );
}

function QuotaDialog({ team, defaults, onClose }: { team: Team; defaults?: TeamQuota; onClose: () => void }) {
  const qc = useQueryClient();
  const [values, setValues] = useState(quotaToForm(team.quota));
  const [problems, setProblems] = useState<string[]>([]);
  const save = useMutation({
    mutationFn: (quota: TeamQuota) => call<Team>(api.PUT("/teams/{team}/quota", { params: { path: { team: team.id } }, body: quota })),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["admin-teams"] });
      onClose();
    },
  });
  return (
    <Dialog title={`Quota of ${team.name}`} onClose={onClose}>
      <form
        className="form"
        onSubmit={(e) => {
          e.preventDefault();
          const { quota, errors } = quotaFromForm(values);
          setProblems(errors);
          if (!errors.length) save.mutate(quota);
        }}
      >
        <span className="muted small">Empty fields use the install default. Applied to {team.namespace} as its ResourceQuota and LimitRange.</span>
        {QUOTA_FIELDS.map((f) => (
          <label key={f.key}>
            {f.label}
            <input aria-label={f.label} value={values[f.key]} placeholder={defaults?.[f.key] !== undefined ? `default ${defaults[f.key]}` : f.hint} onChange={(e) => setValues({ ...values, [f.key]: e.target.value })} />
          </label>
        ))}
        {problems.length > 0 && (
          <div className="note note-bad" role="alert">
            {problems.join(". ")}
          </div>
        )}
        <ErrorNote error={save.error} />
        <div className="row gap end">
          <button type="button" className="btn" onClick={onClose}>
            Cancel
          </button>
          <button type="submit" className="btn btn-primary" disabled={save.isPending}>
            Save quota
          </button>
        </div>
      </form>
    </Dialog>
  );
}

export function AdminAdmins() {
  const install = useInstall();
  if (install.isPending) return <Loading />;
  if (!install.data) return <ErrorNote error={install.error} />;
  return <AdminsList admins={install.data.platformAdmins} />;
}

/** The platform admin list, read-only: no API writes it. */
export function AdminsList({ admins }: { admins: string[] }) {
  return (
    <section className="card">
      <div className="card-head strong">Platform admins</div>
      <ul className="list" aria-label="Platform admins">
        {admins.map((a) => (
          <li key={a} className="pad mono">
            {a}
          </li>
        ))}
      </ul>
      <div className="note note-info">
        Read-only. Platform admins are listed in the PloydConfig <span className="mono">spec.platformAdmins</span>, set with <span className="mono">helm upgrade</span> (value{" "}
        <span className="mono">ployd.platformAdmins</span>) or <span className="mono">kubectl edit ploydconfig ployd</span>. A change takes effect within 30 seconds.
      </div>
    </section>
  );
}
