// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors
//
// Personal API tokens (WP-18b): a token acts as you, with your roles,
// limited to the teams you pick. The secret is shown once.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import { useTeam } from "../App.tsx";
import { api, type ApiToken, call } from "../api.ts";
import { ErrorNote, Loading } from "../components/ui.tsx";
import { ago } from "../format.ts";
import { PageHeader } from "../components/PageHeader.tsx";

export function Tokens() {
  const { me } = useTeam();
  const qc = useQueryClient();
  const list = useQuery({ queryKey: ["tokens"], queryFn: () => call<{ items: ApiToken[] }>(api.GET("/tokens")) });
  const [name, setName] = useState("");
  const [teams, setTeams] = useState<string[]>([]);
  const [days, setDays] = useState("90");
  const [secret, setSecret] = useState("");
  const create = useMutation({
    mutationFn: () =>
      call<ApiToken & { secret: string }>(
        api.POST("/tokens", { body: { name, teams: teams.length ? teams : undefined, expiresInDays: days ? Number(days) : undefined } }),
      ),
    onSuccess: (t) => {
      setSecret(t.secret);
      setName("");
      void qc.invalidateQueries({ queryKey: ["tokens"] });
    },
  });
  const revoke = useMutation({
    mutationFn: (id: string) => call<unknown>(api.DELETE("/tokens/{token}", { params: { path: { token: id } } })),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["tokens"] }),
  });
  const teamName = (id: string) => me.memberships.find((m) => m.team.id === id)?.team.name ?? id;
  return (
    <div className="stack">
      <PageHeader crumbs={[{ label: "Account" }, { label: "API tokens" }]} title="API tokens" description="Personal tokens for the CLI and scripts, limited to the teams you pick. A secret is shown once." />
      {secret && (
        <div className="note note-info" role="status">
          Copy the token now; it is not shown again: <input className="mono" readOnly value={secret} aria-label="New token" onFocus={(e) => e.currentTarget.select()} />
        </div>
      )}
      <section className="card" aria-label="Tokens">
        {list.isPending ? (
          <Loading />
        ) : list.error ? (
          <ErrorNote error={list.error} />
        ) : list.data.items.length === 0 ? (
          <div className="pad muted">No tokens yet.</div>
        ) : (
          <table className="table" aria-label="API tokens">
            <thead>
              <tr>
                <th>Name</th>
                <th>Prefix</th>
                <th>Teams</th>
                <th>Last used</th>
                <th>Expires</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.data.items.map((t) => (
                <tr key={t.id}>
                  <td className="strong">{t.name}</td>
                  <td className="mono">{t.prefix}…</td>
                  <td>{t.teams && t.teams.length > 0 ? t.teams.map(teamName).join(", ") : "All your teams"}</td>
                  <td className="muted">{t.lastUsedAt ? ago(t.lastUsedAt) : "never"}</td>
                  <td className="muted">{t.expiresAt ? new Date(t.expiresAt).toLocaleDateString() : "never"}</td>
                  <td className="actions">
                    <button className="btn btn-small btn-danger-ghost" onClick={() => window.confirm(`Revoke ${t.name}?`) && revoke.mutate(t.id)}>
                      Revoke
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <ErrorNote error={revoke.error} />
      </section>
      <section className="card" aria-label="New token">
        <div className="card-head">
          <h2>New token</h2>
        </div>
        <form
          className="form pad"
          onSubmit={(e) => {
            e.preventDefault();
            create.mutate();
          }}
        >
          <label>
            Name
            <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={100} placeholder="CI deploys" />
          </label>
          <fieldset>
            <legend>Teams (none ticked: all your teams)</legend>
            {me.memberships.map((m) => (
              <label key={m.team.id} className="row gap">
                <input type="checkbox" checked={teams.includes(m.team.id)} onChange={(e) => setTeams(e.target.checked ? [...teams, m.team.id] : teams.filter((x) => x !== m.team.id))} />
                {m.team.name}
              </label>
            ))}
          </fieldset>
          <label>
            Expires after (days)
            <input type="number" min={1} max={365} value={days} onChange={(e) => setDays(e.target.value)} />
          </label>
          <ErrorNote error={create.error} />
          <div>
            <button className="btn btn-primary" type="submit" disabled={create.isPending}>
              Create token
            </button>
          </div>
        </form>
      </section>
    </div>
  );
}
