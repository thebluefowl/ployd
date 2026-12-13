// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

// Teams, memberships and roles (WP-18b). The guard has already checked the
// operation's permission (members:manage, roles:manage, or platform admin
// for creating and deleting teams); these handlers enforce the rest of the
// rules from internal/authz: nobody grants a permission they do not hold,
// and a team that has a member with roles:manage keeps one. Memberships and
// roles are read from Postgres on every request (caller.go), so a change
// applies on the next request. Every change is audited.

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
)

// teamSlugRE is the Team.slug pattern of openapi.yaml (and the teams table).
var teamSlugRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// OutboxKindTeam asks ployd-operator to create or delete a team's
// namespace (payload {id, slug, deleted}; consumer: WP-18c/d).
const OutboxKindTeam = "team"

func errForbidden(msg string) error { return &apiError{http.StatusForbidden, "forbidden", msg} }

// authzError maps internal/authz's validation errors to API errors.
func authzError(err error) error {
	switch {
	case errors.Is(err, authz.ErrEscalation):
		return errForbidden(err.Error())
	case errors.Is(err, authz.ErrLastRoleManager):
		return errConflict("last_owner", err.Error())
	case errors.Is(err, authz.ErrRoleInUse):
		return errConflict("role_in_use", err.Error())
	case errors.Is(err, authz.ErrInvalidRole):
		return errBadRequest(err.Error())
	}
	return err
}

// granter is what c may grant in teamID: their role's permissions, or
// every permission for a platform admin.
func granter(c *Caller, teamID string) []authz.Permission {
	if c.PlatformAdmin {
		cat := authz.Catalogue()
		out := make([]authz.Permission, len(cat))
		for i, p := range cat {
			out[i] = p.Permission
		}
		return out
	}
	return c.Permissions(teamID)
}

func toPerms(ps []string) []authz.Permission {
	out := make([]authz.Permission, len(ps))
	for i, p := range ps {
		out[i] = authz.Permission(p)
	}
	return out
}

func fromPerms(ps []apiv1.PermissionName) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = string(p)
	}
	return out
}

func authzRole(r db.Role) authz.Role {
	return authz.Role{ID: r.ID, Name: r.Name, Template: authz.Template(r.Template), Permissions: toPerms(r.Permissions)}
}

// teamState is a team's roles and memberships, read under the team lock.
type teamState struct {
	roles   map[string]authz.Role
	members map[string]authz.Membership // by user ID
}

func (st teamState) list(override map[string]*authz.Membership) []authz.Membership {
	var out []authz.Membership
	for uid, m := range st.members {
		if o, ok := override[uid]; ok {
			if o != nil {
				out = append(out, *o)
			}
			continue
		}
		out = append(out, m)
	}
	for uid, o := range override {
		if _, ok := st.members[uid]; !ok && o != nil {
			out = append(out, *o)
		}
	}
	return out
}

// lockTeam locks teamID for this transaction and reads its roles and
// memberships.
func lockTeam(ctx context.Context, rp *db.Repos, teamID string) (teamState, error) {
	if err := rp.Teams.Lock(ctx, teamID); err != nil {
		return teamState{}, err
	}
	roles, err := rp.Roles.ListByTeam(ctx, teamID)
	if err != nil {
		return teamState{}, err
	}
	members, err := rp.Memberships.ListByTeam(ctx, teamID)
	if err != nil {
		return teamState{}, err
	}
	st := teamState{roles: map[string]authz.Role{}, members: map[string]authz.Membership{}}
	for _, r := range roles {
		st.roles[r.ID] = authzRole(r)
	}
	for _, m := range members {
		st.members[m.User.ID] = authz.Membership{RoleID: m.Role.ID, ProjectIDs: m.ProjectIDs}
	}
	return st, nil
}

// keepsManager is the lockout guard: a team that has a member with
// roles:manage on the whole team must keep one. A team without one (just
// created, or only mapped members) may be changed freely until it has one.
func keepsManager(roles map[string]authz.Role, beforeMembers, afterMembers []authz.Membership) error {
	if authz.ValidateMembers(roles, beforeMembers) != nil {
		return nil
	}
	return authz.ValidateMembers(roles, afterMembers)
}

// seedTeam creates a team and its three default roles from the templates,
// and asks the operator for its namespace.
func seedTeam(ctx context.Context, rp *db.Repos, slug, name string) (db.Team, error) {
	t, err := rp.Teams.Create(ctx, db.Team{Slug: slug, Name: name})
	if err != nil {
		return db.Team{}, err
	}
	for _, tmpl := range authz.Templates() {
		ar, _ := authz.TemplateRole(tmpl)
		perms := make([]string, len(ar.Permissions))
		for i, p := range ar.Permissions {
			perms[i] = string(p)
		}
		if _, err := rp.Roles.Create(ctx, db.Role{TeamID: t.ID, Name: ar.Name, Template: string(tmpl),
			Permissions: perms}); err != nil {
			return db.Team{}, err
		}
	}
	_, err = rp.Outbox.EnqueuePayload(ctx, OutboxKindTeam, t.ID, map[string]any{"id": t.ID, "slug": t.Slug, "deleted": false})
	return t, err
}

// CreateTeam implements POST /teams (platform admins).
func (s *Server) CreateTeam(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	var in apiv1.TeamCreate
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if !teamSlugRE.MatchString(in.Slug) {
		s.fail(w, r, errBadRequest("slug must be 1 to 32 lower-case letters, digits or dashes"))
		return
	}
	if in.Name == "" || len(in.Name) > 100 {
		s.fail(w, r, errBadRequest("name must be 1 to 100 characters"))
		return
	}
	var t db.Team
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if t, err = seedTeam(ctx, rp, in.Slug, in.Name); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.ID, "team.create", "team", t.ID, map[string]any{"slug": t.Slug, "name": t.Name})
	})
	if errors.Is(err, db.ErrConflict) {
		err = errConflict("conflict", "a team with this slug already exists")
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, teamToAPI(t))
}

// UpdateTeam implements PATCH /teams/{team}.
func (s *Server) UpdateTeam(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := *targetFrom(r).Team
	var in apiv1.TeamUpdate
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" || len(n) > 100 {
			s.fail(w, r, errBadRequest("name must be 1 to 100 characters"))
			return
		}
		t.Name = n
	}
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if t, err = rp.Teams.Update(ctx, t); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.ID, "team.update", "team", t.ID, map[string]any{"name": t.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, teamToAPI(t))
}

// DeleteTeam implements DELETE /teams/{team} (platform admins; only a
// team without projects).
func (s *Server) DeleteTeam(w http.ResponseWriter, r *http.Request, teamID apiv1.TeamId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	// A platform-admin operation: the guard resolves no target.
	t, err := s.store.Teams.Get(ctx, teamID)
	if err != nil {
		s.fail(w, r, notFound(err))
		return
	}
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Teams.Lock(ctx, t.ID); err != nil {
			return err
		}
		n, err := rp.Teams.CountProjects(ctx, t.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return errConflict("team_not_empty", "delete the team's projects first")
		}
		// Team API tokens and memberships hold roles (ON DELETE RESTRICT);
		// they go with the team.
		if err := rp.Teams.DeleteMembersAndTokens(ctx, t.ID); err != nil {
			return err
		}
		if err := rp.Teams.Delete(ctx, t.ID); err != nil {
			return err
		}
		if _, err := rp.Outbox.EnqueuePayload(ctx, OutboxKindTeam, t.ID,
			map[string]any{"id": t.ID, "slug": t.Slug, "deleted": true}); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.ID, "team.delete", "team", t.ID, map[string]any{"slug": t.Slug})
	})
	if errors.Is(err, db.ErrReferenced) {
		err = errConflict("team_not_empty", "the team still owns objects: "+err.Error())
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SetMember implements PUT /teams/{team}/members/{user}.
func (s *Server) SetMember(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId, userID string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	var in apiv1.SetMemberJSONBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.RoleId == "" {
		s.fail(w, r, errBadRequest("roleId is required"))
		return
	}
	var projectIDs []string
	if in.ProjectIds != nil {
		projectIDs = slices.Compact(slices.Sorted(slices.Values(*in.ProjectIds)))
	}
	var out db.Member
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		u, err := rp.Users.Get(ctx, userID)
		if err != nil {
			return notFound(err)
		}
		role, err := rp.Roles.Get(ctx, in.RoleId)
		if errors.Is(err, db.ErrNotFound) || (err == nil && role.TeamID != team.ID) {
			return errBadRequest("roleId is not a role of this team")
		}
		if err != nil {
			return err
		}
		for _, pid := range projectIDs {
			p, err := rp.Projects.Get(ctx, pid)
			if errors.Is(err, db.ErrNotFound) || (err == nil && p.TeamID != team.ID) {
				return errBadRequest("projectIds: " + pid + " is not a project of this team")
			}
			if err != nil {
				return err
			}
		}
		st, err := lockTeam(ctx, rp, team.ID)
		if err != nil {
			return err
		}
		prev, existed := st.members[u.ID]
		if existed && !c.Allowed(authz.RolesManage, team.ID, "") {
			return errForbidden("changing a member's role or projects needs roles:manage")
		}
		if err := authz.CanGrant(granter(c, team.ID), toPerms(role.Permissions)); err != nil {
			return authzError(err)
		}
		next := authz.Membership{RoleID: role.ID, ProjectIDs: projectIDs}
		if err := keepsManager(st.roles, st.list(nil),
			st.list(map[string]*authz.Membership{u.ID: &next})); err != nil {
			return authzError(err)
		}
		action := "member.add"
		details := map[string]any{"role": role.Name, "roleId": role.ID, "projectIds": nonNil(projectIDs)}
		if existed {
			action = "member.update"
			details["previousRoleId"], details["previousProjectIds"] = prev.RoleID, nonNil(prev.ProjectIDs)
			_, err = rp.Memberships.SetRole(ctx, u.ID, team.ID, role.ID, projectIDs)
		} else {
			_, err = rp.Memberships.Add(ctx, u.ID, team.ID, role.ID, projectIDs)
		}
		if err != nil {
			return err
		}
		if err := s.auditTx(ctx, rp, c, team.ID, action, "user", u.ID, details); err != nil {
			return err
		}
		out = db.Member{User: u, Role: role, ProjectIDs: projectIDs}
		return nil
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apiv1.Member{User: userToAPI(out.User), RoleId: out.Role.ID,
		RoleName: new(out.Role.Name), ProjectIds: nonNil(out.ProjectIDs)})
}

// RemoveMember implements DELETE /teams/{team}/members/{user}.
func (s *Server) RemoveMember(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId, userID string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		st, err := lockTeam(ctx, rp, team.ID)
		if err != nil {
			return err
		}
		prev, ok := st.members[userID]
		if !ok {
			return errNotFound("not a member of this team")
		}
		if err := keepsManager(st.roles, st.list(nil),
			st.list(map[string]*authz.Membership{userID: nil})); err != nil {
			return authzError(err)
		}
		if err := rp.Memberships.Remove(ctx, userID, team.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, team.ID, "member.remove", "user", userID,
			map[string]any{"roleId": prev.RoleID, "role": st.roles[prev.RoleID].Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// CreateRole implements POST /teams/{team}/roles: a custom role.
func (s *Server) CreateRole(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	var in apiv1.RoleCreate
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	perms := fromPerms(in.Permissions)
	ar := authz.Role{Name: strings.TrimSpace(in.Name), Template: authz.TemplateCustom, Permissions: toPerms(perms)}
	if err := authz.ValidateRoleCreate(granter(c, team.ID), ar); err != nil {
		s.fail(w, r, authzError(err))
		return
	}
	var role db.Role
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if role, err = rp.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: ar.Name, Template: db.TemplateCustom,
			Permissions: perms}); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, team.ID, "role.create", "role", role.ID,
			map[string]any{"name": role.Name, "permissions": role.Permissions})
	})
	if errors.Is(err, db.ErrConflict) {
		err = errConflict("conflict", "the team already has a role with this name")
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, roleToAPI(role, 0))
}

func teamRole(ctx context.Context, rp *db.Repos, teamID, roleID string) (db.Role, error) {
	role, err := rp.Roles.Get(ctx, roleID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && role.TeamID != teamID) {
		return db.Role{}, errNotFound("no such role in this team")
	}
	return role, err
}

// UpdateRole implements PATCH /teams/{team}/roles/{role}.
func (s *Server) UpdateRole(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId, roleID apiv1.RoleId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	var in apiv1.RoleUpdate
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	var role db.Role
	var members int
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		st, err := lockTeam(ctx, rp, team.ID)
		if err != nil {
			return err
		}
		before, err := teamRole(ctx, rp, team.ID, roleID)
		if err != nil {
			return err
		}
		after := before
		if in.Name != nil {
			after.Name = strings.TrimSpace(*in.Name)
		}
		if in.Permissions != nil {
			after.Permissions = fromPerms(*in.Permissions)
		}
		err = authz.ValidateRoleEdit(granter(c, team.ID), authzRole(before), authzRole(after), st.roles, st.list(nil))
		if errors.Is(err, authz.ErrLastRoleManager) && authz.ValidateMembers(st.roles, st.list(nil)) != nil {
			err = nil // the team had no manager before either (keepsManager)
		}
		if err != nil {
			return authzError(err)
		}
		if role, err = rp.Roles.Update(ctx, after); err != nil {
			return err
		}
		if members, err = rp.Memberships.CountByRole(ctx, role.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, team.ID, "role.update", "role", role.ID, map[string]any{"name": role.Name,
			"permissions": role.Permissions, "previousName": before.Name, "previousPermissions": before.Permissions})
	})
	if errors.Is(err, db.ErrConflict) {
		err = errConflict("conflict", "the team already has a role with this name")
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, roleToAPI(role, members))
}

// DeleteRole implements DELETE /teams/{team}/roles/{role}: a custom role
// nobody holds. The three default roles stay (sign-in seeds members from
// them); they can be edited instead.
func (s *Server) DeleteRole(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId, roleID apiv1.RoleId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if _, err := lockTeam(ctx, rp, team.ID); err != nil {
			return err
		}
		role, err := teamRole(ctx, rp, team.ID, roleID)
		if err != nil {
			return err
		}
		if role.Template != db.TemplateCustom {
			return errConflict("conflict", "a default role cannot be deleted; edit its permissions instead")
		}
		m, err := rp.Memberships.CountByRole(ctx, role.ID)
		if err != nil {
			return err
		}
		tk, err := rp.Tokens.CountByRole(ctx, role.ID)
		if err != nil {
			return err
		}
		if err := authz.ValidateRoleDelete(m + tk); err != nil {
			return authzError(err)
		}
		if err := rp.Roles.Delete(ctx, role.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, team.ID, "role.delete", "role", role.ID, map[string]any{"name": role.Name})
	})
	if errors.Is(err, db.ErrReferenced) {
		err = errConflict("role_in_use", "the role is held by a member or token")
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
