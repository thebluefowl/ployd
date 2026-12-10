// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
)

// EventSecretRevealed is emitted by the break-glass reveal (WP-18e).
const EventSecretRevealed = "secret.revealed"

// RevealEnvVar implements POST /env-vars/{envVar}/reveal, the break-glass
// read of a secret value. The guard admitted platform admins and members
// who may change the variable (secrets:<scope>); here the reason is
// required, and in one transaction the read is written to the audit log
// and a secret.revealed event names the team's role managers, whom the
// dashboard alerts.
func (s *Server) RevealEnvVar(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.RevealEnvVarJSONBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	reason := strings.TrimSpace(in.Reason)
	if n := utf8.RuneCountInString(reason); n < 10 || n > 1000 {
		s.fail(w, r, errBadRequest("reason must be 10 to 1000 characters"))
		return
	}
	var v db.EnvVar
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if v, err = rp.EnvVars.GetWithValue(ctx, t.EnvVar.ID); err != nil {
			return err
		}
		members, err := rp.Memberships.ListByTeam(ctx, t.Team.ID)
		if err != nil {
			return err
		}
		notify := []string{}
		for _, m := range members {
			if authz.Allow(toPerms(m.Role.Permissions), m.ProjectIDs, authz.RolesManage, "") {
				notify = append(notify, m.User.ID)
			}
		}
		slices.Sort(notify)
		if err := s.auditTx(ctx, rp, c, t.Team.ID, "secret.reveal", "env_var", v.ID, map[string]any{
			"key": v.Key, "scope": v.Scope, "kind": v.Kind, "projectId": t.Project.ID, "reason": reason,
		}); err != nil {
			return err
		}
		_, err = rp.Events.Insert(ctx, db.Event{Type: EventSecretRevealed, TeamID: t.Team.ID, ProjectID: &t.Project.ID,
			Actor: c.Actor(), Data: map[string]any{"envVarId": v.ID, "key": v.Key, "scope": v.Scope,
				"reason": reason, "notify": notify}})
		return err
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := envVarToAPI(v, *t.Project)
	out.Value = new(v.Value)
	writeJSON(w, http.StatusOK, out)
}
