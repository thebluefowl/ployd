// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// The team page (WP-18b): members and their roles, the role editor, and
// the break-glass reveals the team's role managers are told about. The API
// enforces every rule (nobody grants a permission they lack, the last
// roles:manage holder stays); the page only greys out what it knows the
// user cannot do.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import { useTeam } from "../App.tsx";
import { api, call, type Member, type PloydEvent, type Role, type Schemas } from "../api.ts";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { NotificationChannels } from "./Alerts.tsx";
import { type Permission, useCan } from "../permissions.tsx";
import { PageHeader } from "../components/PageHeader.tsx";

type PermissionInfo = Schemas["Permission"];

/**
 * Whether a role editor may tick permission p: granting needs holding it
 * (undefined mine = platform admin, may grant anything); taking one off
 * never does.
 */
export function canToggle(mine: readonly string[] | undefined, p: string, checked: boolean): boolean {
  return checked || !mine || mine.includes(p);
}

export function Team() {
  const { me, teamId } = useTeam();
  const can = useCan();
  const mine = me.memberships.find((m) => m.team.id === teamId)?.permissions;
  const roles = useQuery({ queryKey: ["roles", teamId], queryFn: () => call<{ items: Role[] }>(api.GET("/teams/{team}/roles", { params: { path: { team: teamId } } })), enabled: !!teamId });
  const members = useQuery({ queryKey: ["members", teamId], queryFn: () => call<{ items: Member[] }>(api.GET("/teams/{team}/members", { params: { path: { team: teamId } } })), enabled: !!teamId });
  const perms = useQuery({ queryKey: ["permissions"], queryFn: () => call<{ items: PermissionInfo[] }>(api.GET("/permissions")), staleTime: Infinity });
  const team = me.memberships.find((m) => m.team.id === teamId)?.team.name ?? "Team";
  if (!teamId) return <div className="pad muted">You are not a member of any team.</div>;
  if (roles.isPending || members.isPending || perms.isPending) return <Loading />;
  const error = roles.error ?? members.error ?? perms.error;
  if (error) return <ErrorNote error={error} />;
  return (
    <div className="stack">
      <PageHeader crumbs={[{ label: team }, { label: "Members" }]} title={team} description="Members, their roles, and what each role can do in this team." />
      <Members teamId={teamId} members={members.data!.items} roles={roles.data!.items} canManage={can("members:manage")} canAssign={can("members:manage")} mine={me.platformAdmin ? undefined : mine} />
      <Roles teamId={teamId} roles={roles.data!.items} catalogue={perms.data!.items} canManage={can("roles:manage")} mine={me.platformAdmin ? undefined : mine} />
      <NotificationChannels teamId={teamId} />
      {can("roles:manage") && <Reveals teamId={teamId} />}
    </div>
  );
}

function grantable(mine: readonly string[] | undefined, r: Role): boolean {
  return !mine || r.permissions.every((p) => mine.includes(p));
}

function Members({ teamId, members, roles, canManage, canAssign, mine }: { teamId: string; members: Member[]; roles: Role[]; canManage: boolean; canAssign: boolean; mine: readonly string[] | undefined }) {
  const qc = useQueryClient();
  const done = () => {
    void qc.invalidateQueries({ queryKey: ["members", teamId] });
    void qc.invalidateQueries({ queryKey: ["roles", teamId] });
    void qc.invalidateQueries({ queryKey: ["me"] });
  };
  const set = useMutation({
    mutationFn: (m: { user: string; roleId: string; projectIds?: string[] }) =>
      call<Member>(api.PUT("/teams/{team}/members/{user}", { params: { path: { team: teamId, user: m.user } }, body: { roleId: m.roleId, projectIds: m.projectIds } })),
    onSuccess: done,
  });
  const remove = useMutation({
    mutationFn: (user: string) => call<unknown>(api.DELETE("/teams/{team}/members/{user}", { params: { path: { team: teamId, user } } })),
    onSuccess: done,
  });
  const [newUser, setNewUser] = useState("");
  const [newRole, setNewRole] = useState("");
  return (
    <section className="card" aria-label="Members">
      <div className="card-head">
        <h2>Members</h2>
      </div>
      <table className="table" aria-label="Team members">
        <thead>
          <tr>
            <th>Name</th>
            <th>Role</th>
            <th>Projects</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {members.map((m) => (
            <tr key={m.user.id} data-user={m.user.id}>
              <td>
                {m.user.name} <span className="muted small">{m.user.email ?? m.user.githubLogin}</span>
              </td>
              <td>
                {canAssign ? (
                  <select aria-label={`Role of ${m.user.name}`} value={m.roleId} onChange={(e) => set.mutate({ user: m.user.id, roleId: e.target.value, projectIds: m.projectIds })}>
                    {roles.map((r) => (
                      <option key={r.id} value={r.id} disabled={!grantable(mine, r)}>
                        {r.name}
                      </option>
                    ))}
                  </select>
                ) : (
                  m.roleName
                )}
              </td>
              <td className="muted small">{m.projectIds.length === 0 ? "All projects" : `${m.projectIds.length} project(s)`}</td>
              <td className="actions">
                {canManage && (
                  <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Remove ${m.user.name} from the team?`) && remove.mutate(m.user.id)}>
                    Remove
                  </button>
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      <ErrorNote error={set.error ?? remove.error} />
      {canManage && (
        <form
          className="form pad row gap"
          aria-label="Add member"
          onSubmit={(e) => {
            e.preventDefault();
            set.mutate({ user: newUser.trim(), roleId: newRole }, { onSuccess: () => setNewUser("") });
          }}
        >
          <label className="grow">
            User ID
            <input className="mono" value={newUser} onChange={(e) => setNewUser(e.target.value)} required placeholder="usr_…" />
          </label>
          <label>
            Role
            <select value={newRole} onChange={(e) => setNewRole(e.target.value)} required>
              <option value="">Choose…</option>
              {roles.map((r) => (
                <option key={r.id} value={r.id} disabled={!grantable(mine, r)}>
                  {r.name}
                </option>
              ))}
            </select>
          </label>
          <button className="btn btn-primary" type="submit" disabled={set.isPending}>
            Add member
          </button>
        </form>
      )}
    </section>
  );
}

function Roles({ teamId, roles, catalogue, canManage, mine }: { teamId: string; roles: Role[]; catalogue: PermissionInfo[]; canManage: boolean; mine: readonly string[] | undefined }) {
  const [editing, setEditing] = useState<string | undefined>();
  return (
    <section className="card" aria-label="Roles">
      <div className="card-head">
        <h2>Roles</h2>
        <span className="muted small">Owner, Developer and Viewer are templates you can edit; add custom roles for anything else.</span>
      </div>
      <div className="stack pad">
        {roles.map((r) =>
          editing === r.id ? (
            <RoleEditor key={r.id} teamId={teamId} role={r} catalogue={catalogue} mine={mine} onDone={() => setEditing(undefined)} />
          ) : (
            <div key={r.id} className="row gap" data-role={r.name}>
              <strong>{r.name}</strong>
              <span className="muted small">
                {r.template !== "custom" ? `${r.template} template · ` : ""}
                {r.memberCount} member(s) · {r.permissions.join(", ") || "no permissions"}
              </span>
              <span className="spacer" />
              {canManage && (
                <button className="btn btn-small" onClick={() => setEditing(r.id)}>
                  Edit
                </button>
              )}
            </div>
          ),
        )}
        {canManage && (editing === "new" ? <RoleEditor teamId={teamId} catalogue={catalogue} mine={mine} onDone={() => setEditing(undefined)} /> : (
          <div>
            <button className="btn" onClick={() => setEditing("new")}>
              New role
            </button>
          </div>
        ))}
      </div>
    </section>
  );
}

export function RoleEditor({ teamId, role, catalogue, mine, onDone }: { teamId: string; role?: Role; catalogue: PermissionInfo[]; mine: readonly string[] | undefined; onDone: () => void }) {
  const qc = useQueryClient();
  const [name, setName] = useState(role?.name ?? "");
  const [chosen, setChosen] = useState<string[]>(role?.permissions ?? ["view"]);
  const ok = () => {
    void qc.invalidateQueries({ queryKey: ["roles", teamId] });
    void qc.invalidateQueries({ queryKey: ["me"] });
    onDone();
  };
  const save = useMutation({
    mutationFn: () => {
      const permissions = chosen as Permission[];
      return role
        ? call<Role>(api.PATCH("/teams/{team}/roles/{role}", { params: { path: { team: teamId, role: role.id } }, body: { name, permissions } }))
        : call<Role>(api.POST("/teams/{team}/roles", { params: { path: { team: teamId } }, body: { name, permissions } }));
    },
    onSuccess: ok,
  });
  const del = useMutation({
    mutationFn: () => call<unknown>(api.DELETE("/teams/{team}/roles/{role}", { params: { path: { team: teamId, role: role!.id } } })),
    onSuccess: ok,
  });
  return (
    <form
      className="form card pad"
      aria-label={role ? `Edit role ${role.name}` : "New role"}
      onSubmit={(e) => {
        e.preventDefault();
        save.mutate();
      }}
    >
      <label>
        Name
        <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={100} />
      </label>
      <fieldset>
        <legend>Permissions</legend>
        {catalogue.map((p) => {
          const checked = chosen.includes(p.name);
          const enabled = canToggle(mine, p.name, checked);
          return (
            <label key={p.name} className="row gap" title={enabled ? undefined : "You cannot grant a permission you do not hold"}>
              <input
                type="checkbox"
                checked={checked}
                disabled={!enabled}
                onChange={(e) => setChosen(e.target.checked ? [...chosen, p.name] : chosen.filter((x) => x !== p.name))}
              />
              <span className="mono">{p.name}</span> <span className="muted small">{p.description}</span>
            </label>
          );
        })}
      </fieldset>
      <ErrorNote error={save.error ?? del.error} />
      <div className="row gap end">
        {role && role.template === "custom" && (
          <button type="button" className="btn btn-danger-ghost" onClick={() => window.confirm(`Delete the role ${role.name}?`) && del.mutate()}>
            Delete role
          </button>
        )}
        <button type="button" className="btn" onClick={onDone}>
          Cancel
        </button>
        <button className="btn btn-primary" type="submit" disabled={save.isPending}>
          Save
        </button>
      </div>
    </form>
  );
}

/** The secret.revealed events of the team: who read which secret and why. */
function Reveals({ teamId }: { teamId: string }) {
  const evs = useQuery({
    queryKey: ["events", teamId, "secret.revealed"],
    queryFn: () => call<{ items: PloydEvent[] }>(api.GET("/events", { params: { query: { team: teamId, type: "secret.revealed" } } })),
  });
  if (evs.isPending || !evs.data || evs.data.items.length === 0) return null;
  return (
    <section className="card" aria-label="Secret reveals">
      <div className="card-head">
        <h2>Break-glass reveals</h2>
      </div>
      <ul className="pad stack">
        {evs.data.items.map((e) => (
          <li key={e.id} className="note note-warn">
            <strong>{e.actor.name ?? e.actor.id}</strong> revealed <span className="mono">{String(e.data.key)}</span> ({String(e.data.scope)}) {ago(e.occurredAt)}: “{String(e.data.reason)}”
          </li>
        ))}
      </ul>
    </section>
  );
}
