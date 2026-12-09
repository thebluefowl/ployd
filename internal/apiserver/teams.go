// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"net/http"
	"slices"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
)

// ListTeams implements GET /teams: the caller's teams (every team for a
// platform admin).
func (s *Server) ListTeams(w http.ResponseWriter, r *http.Request, params apiv1.ListTeamsParams) {
	c, _ := CallerFrom(r.Context())
	if c.PlatformAdmin {
		ts, next, err := s.store.Teams.List(r.Context(), page(params.Cursor, params.Limit))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out := make([]apiv1.Team, len(ts))
		for i, t := range ts {
			out[i] = teamToAPI(t)
		}
		writeJSON(w, http.StatusOK, apiv1.TeamList{Items: out, NextCursor: optString(next)})
		return
	}
	out := []apiv1.Team{}
	for _, m := range c.Memberships {
		out = append(out, teamToAPI(m.Team))
	}
	slices.SortFunc(out, func(a, b apiv1.Team) int { return strings.Compare(a.Slug, b.Slug) })
	writeJSON(w, http.StatusOK, apiv1.TeamList{Items: out})
}

// GetTeam implements GET /teams/{team}.
func (s *Server) GetTeam(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	writeJSON(w, http.StatusOK, teamToAPI(*targetFrom(r).Team))
}

// ListMembers implements GET /teams/{team}/members (one page: Phase 1
// teams are small).
func (s *Server) ListMembers(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId, _ apiv1.ListMembersParams) {
	ms, err := s.store.Memberships.ListByTeam(r.Context(), targetFrom(r).Team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.Member, len(ms))
	for i, m := range ms {
		out[i] = apiv1.Member{User: userToAPI(m.User), RoleId: m.Role.ID, RoleName: new(m.Role.Name),
			ProjectIds: nonNil(m.ProjectIDs)}
	}
	writeJSON(w, http.StatusOK, apiv1.MemberList{Items: out})
}

// ListPermissions implements GET /permissions.
func (s *Server) ListPermissions(w http.ResponseWriter, _ *http.Request) {
	cat := authz.Catalogue()
	out := make([]apiv1.Permission, len(cat))
	for i, p := range cat {
		out[i] = apiv1.Permission{Name: apiv1.PermissionName(p.Permission), Description: p.Description,
			Environment: apiv1.PermissionEnvironment(p.Environment)}
	}
	writeJSON(w, http.StatusOK, apiv1.PermissionList{Items: out})
}

func (s *Server) roleOut(r *http.Request, role db.Role) (apiv1.Role, error) {
	n, err := s.store.Memberships.CountByRole(r.Context(), role.ID)
	return roleToAPI(role, n), err
}

// ListRoles implements GET /teams/{team}/roles.
func (s *Server) ListRoles(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	roles, err := s.store.Roles.ListByTeam(r.Context(), targetFrom(r).Team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.Role, len(roles))
	for i, role := range roles {
		if out[i], err = s.roleOut(r, role); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, apiv1.RoleList{Items: out})
}

// GetRole implements GET /teams/{team}/roles/{role}.
func (s *Server) GetRole(w http.ResponseWriter, r *http.Request, team apiv1.TeamId, role apiv1.RoleId) {
	ro, err := s.store.Roles.Get(r.Context(), role)
	if err != nil || ro.TeamID != team {
		s.fail(w, r, errNotFound("no such role in this team"))
		return
	}
	out, err := s.roleOut(r, ro)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
