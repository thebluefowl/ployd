// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package authz is Ployd's team role-based access control: the permission
// catalogue, the built-in role templates, the check every API handler makes
// (Allow) and the lockout guard for role and membership edits.
//
// It replaces the old fixed owner/developer/viewer ladder (former open
// choice UC2, decided 2026-12-08: "RBAC should control who can deploy").
// Who may deploy, roll back, promote or read secrets is no longer
// hard-coded: it is a permission granted by a team's editable roles.
//
// contracts/openapi.yaml mirrors this catalogue (`x-ployd-permission` on
// every operation, the Permission schema); contracts_test.go keeps the two
// in sync. The package is pure: no I/O, no dependencies beyond the
// standard library.
package authz

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Permission is a stable string; it is stored in the database and sent in
// the API, so a name is never changed or reused.
type Permission string

// The permission catalogue.
const (
	ProjectRead   Permission = "project.read"
	ProjectCreate Permission = "project.create"
	ProjectUpdate Permission = "project.update"
	ProjectDelete Permission = "project.delete"

	BuildRead    Permission = "build.read"
	BuildCancel  Permission = "build.cancel"
	BuildApprove Permission = "build.approve"

	Deploy     Permission = "deploy"
	Rollback   Permission = "rollback"
	Promote    Permission = "promote"
	ReleasePin Permission = "release.pin"

	EnvRead      Permission = "env.read"
	EnvWrite     Permission = "env.write"
	SecretReveal Permission = "secret.reveal"

	EnvironmentWake  Permission = "environment.wake"
	EnvironmentShare Permission = "environment.share"

	DomainManage Permission = "domain.manage"

	JobRead   Permission = "job.read"
	JobManage Permission = "job.manage"
	JobRun    Permission = "job.run"

	MemberRead   Permission = "member.read"
	MemberManage Permission = "member.manage"
	RoleManage   Permission = "role.manage"
	TokenManage  Permission = "token.manage"

	EventRead Permission = "event.read"
)

// Info describes one permission of the catalogue.
type Info struct {
	Permission  Permission
	Description string
	// Scoped permissions are granted per environment scope; the others
	// ignore scopes.
	Scoped bool
}

var catalogue = []Info{
	{ProjectRead, "See the team's projects, their environments, releases and domains.", false},
	{ProjectCreate, "Create a project from a GitHub repository.", false},
	{ProjectUpdate, "Change a project's settings.", false},
	{ProjectDelete, "Delete a project with its environments, releases and jobs.", false},
	{BuildRead, "See builds and their logs.", false},
	{BuildCancel, "Cancel a queued or running build.", false},
	{BuildApprove, "Approve a build from a fork pull request.", false},
	{Deploy, "Create a release in an environment: build and deploy a branch, redeploy, resume auto-deploy, delete a preview.", true},
	{Rollback, "Point an environment at an earlier release.", true},
	{Promote, "Promote a preview release to production.", false},
	{ReleasePin, "Pin or unpin a release so it is never garbage-collected.", false},
	{EnvRead, "See env var names, kinds and metadata, and the values of vars that reach the browser.", true},
	{EnvWrite, "Create, import, change and delete env vars.", true},
	{SecretReveal, "Read the value of an env var that does not reach the browser.", true},
	{EnvironmentWake, "Wake a sleeping preview.", true},
	{EnvironmentShare, "Create a share link that opens a protected environment without signing in.", true},
	{DomainManage, "Add, verify and remove custom domains.", false},
	{JobRead, "See jobs and their runs.", false},
	{JobManage, "Create, change and delete jobs.", false},
	{JobRun, "Run a job now.", false},
	{MemberRead, "See the team and its members and roles.", false},
	{MemberManage, "Rename the team, add and remove members and change their role.", false},
	{RoleManage, "Create, edit and delete the team's roles.", false},
	{TokenManage, "Create and revoke the team's API tokens.", false},
	{EventRead, "See the team's events.", false},
}

// Catalogue returns every permission, in a stable order.
func Catalogue() []Info { return slices.Clone(catalogue) }

// Lookup returns a permission's catalogue entry.
func Lookup(p Permission) (Info, bool) {
	for _, i := range catalogue {
		if i.Permission == p {
			return i, true
		}
	}
	return Info{}, false
}

// Scoped reports whether p is granted per scope. Unknown permissions are not.
func (p Permission) Scoped() bool {
	i, ok := Lookup(p)
	return ok && i.Scoped
}

// Scope is the environment scope a scoped permission applies to.
type Scope string

// Scopes. "branch:<name>" may be added later; Allow treats an unknown scope
// as matching only an all-scopes grant.
const (
	ScopeProduction Scope = "production"
	ScopePreview    Scope = "preview"
)

// Scopes lists the scopes a grant may name.
func Scopes() []Scope { return []Scope{ScopeProduction, ScopePreview} }

func validScope(s Scope) bool { return slices.Contains(Scopes(), s) }

// ScopeOfEnvironmentKind is the scope of an operation on an environment:
// its kind ("production" or "preview").
func ScopeOfEnvironmentKind(kind string) Scope {
	if kind == string(ScopeProduction) {
		return ScopeProduction
	}
	return ScopePreview
}

// ScopeOfEnvVar is the scope of an operation on an env var, from the var's
// EnvScope: production stays production; preview and branch:<name> are
// preview.
func ScopeOfEnvVar(envScope string) Scope {
	if envScope == string(ScopeProduction) {
		return ScopeProduction
	}
	return ScopePreview
}

// Grant gives one permission. For a scoped permission an empty Scopes means
// every scope; unscoped permissions ignore Scopes.
type Grant struct {
	Permission Permission
	Scopes     []Scope
}

// Template names a built-in role a team is seeded with.
type Template string

// The built-in templates.
const (
	TemplateOwner     Template = "owner"
	TemplateDeveloper Template = "developer"
	TemplateViewer    Template = "viewer"
)

// Role is a team's role. Template is set on the three roles seeded when the
// team is created and empty on custom roles.
type Role struct {
	ID       string
	Name     string
	Template Template
	Grants   []Grant
}

// Allow reports whether the role grants p in scope s. For a scoped
// permission, s must be matched by the grant (a grant with no scopes matches
// every scope; an empty s matches only such a grant). s is ignored for an
// unscoped permission.
func Allow(r Role, p Permission, s Scope) bool {
	scoped := p.Scoped()
	for _, g := range r.Grants {
		if g.Permission != p {
			continue
		}
		if !scoped || len(g.Scopes) == 0 {
			return true
		}
		if s != "" && slices.Contains(g.Scopes, s) {
			return true
		}
	}
	return false
}

// AllowedScopes returns the scopes in which r grants the scoped permission
// p, or nil. It is for filtering lists (env vars of several scopes).
func AllowedScopes(r Role, p Permission) []Scope {
	var out []Scope
	for _, s := range Scopes() {
		if Allow(r, p, s) {
			out = append(out, s)
		}
	}
	return out
}

func all(ps ...Permission) []Grant {
	gs := make([]Grant, len(ps))
	for i, p := range ps {
		gs[i] = Grant{Permission: p}
	}
	return gs
}

func preview(ps ...Permission) []Grant {
	gs := make([]Grant, len(ps))
	for i, p := range ps {
		gs[i] = Grant{Permission: p, Scopes: []Scope{ScopePreview}}
	}
	return gs
}

// TemplateRole returns the role a team is seeded with for t. The grants are
// defaults only: a member with role.manage may change them afterwards
// (except the owner role's lockout permissions, see ValidateRoleEdit).
func TemplateRole(t Template) (Role, bool) {
	switch t {
	case TemplateOwner:
		var ps []Permission
		for _, i := range catalogue {
			ps = append(ps, i.Permission)
		}
		return Role{Name: "Owner", Template: t, Grants: all(ps...)}, true
	case TemplateDeveloper:
		// Production deploy, rollback, promote, env.write and secret.reveal
		// are deliberately left out: the old UC2 default, now only a
		// default an owner can change.
		gs := all(ProjectRead, ProjectCreate, ProjectUpdate,
			BuildRead, BuildCancel, BuildApprove,
			EnvRead,
			JobRead, JobRun,
			MemberRead, EventRead)
		gs = append(gs, preview(Deploy, Rollback, EnvWrite, SecretReveal,
			EnvironmentWake, EnvironmentShare)...)
		return Role{Name: "Developer", Template: t, Grants: gs}, true
	case TemplateViewer:
		// env.read without secret.reveal: names and browser-visible values
		// only.
		return Role{Name: "Viewer", Template: t, Grants: all(
			ProjectRead, BuildRead, EnvRead, JobRead, MemberRead, EventRead)}, true
	}
	return Role{}, false
}

// Templates lists the built-in templates in seeding order.
func Templates() []Template {
	return []Template{TemplateOwner, TemplateDeveloper, TemplateViewer}
}

// Errors returned by the validators. The API maps ErrOwnerRoleLocked and
// ErrBuiltInRole to `role_locked`, ErrRoleInUse to `role_in_use`,
// ErrLastAdmin to `last_owner` and the rest to `bad_request`.
var (
	ErrInvalidRole     = errors.New("invalid role")
	ErrOwnerRoleLocked = errors.New("the owner role must keep role.manage and member.manage in every scope")
	ErrBuiltInRole     = errors.New("built-in roles cannot be deleted")
	ErrRoleInUse       = errors.New("the role is held by a member or token")
	ErrLastAdmin       = errors.New("the team would have no member who can manage roles and members")
)

// LockoutPermissions are the permissions a team must always have at least
// one member holding, and the seeded owner role can never lose.
var LockoutPermissions = []Permission{RoleManage, MemberManage}

// ValidateRole checks a role's shape: a name, known permissions, each named
// once, and valid scopes only on scoped permissions.
func ValidateRole(r Role) error {
	if strings.TrimSpace(r.Name) == "" || len(r.Name) > 100 {
		return fmt.Errorf("%w: name must be 1 to 100 characters", ErrInvalidRole)
	}
	if r.Template != "" && !slices.Contains(Templates(), r.Template) {
		return fmt.Errorf("%w: unknown template %q", ErrInvalidRole, r.Template)
	}
	seen := map[Permission]bool{}
	for _, g := range r.Grants {
		info, ok := Lookup(g.Permission)
		if !ok {
			return fmt.Errorf("%w: unknown permission %q", ErrInvalidRole, g.Permission)
		}
		if seen[g.Permission] {
			return fmt.Errorf("%w: %s granted twice", ErrInvalidRole, g.Permission)
		}
		seen[g.Permission] = true
		if !info.Scoped && len(g.Scopes) > 0 {
			return fmt.Errorf("%w: %s is not scoped", ErrInvalidRole, g.Permission)
		}
		for i, s := range g.Scopes {
			if !validScope(s) {
				return fmt.Errorf("%w: unknown scope %q", ErrInvalidRole, s)
			}
			if slices.Contains(g.Scopes[:i], s) {
				return fmt.Errorf("%w: scope %s named twice on %s", ErrInvalidRole, s, g.Permission)
			}
		}
	}
	return nil
}

// ValidateRoleEdit checks an edit of before into after: after must be a
// valid role, the template cannot change, and the seeded owner role keeps
// the lockout permissions.
func ValidateRoleEdit(before, after Role) error {
	if err := ValidateRole(after); err != nil {
		return err
	}
	if before.Template != after.Template {
		return fmt.Errorf("%w: a role's template cannot change", ErrInvalidRole)
	}
	if after.Template == TemplateOwner {
		for _, p := range LockoutPermissions {
			if !Allow(after, p, "") {
				return ErrOwnerRoleLocked
			}
		}
	}
	return nil
}

// ValidateRoleCreate checks a new custom role: valid, and not claiming a
// built-in template.
func ValidateRoleCreate(r Role) error {
	if r.Template != "" {
		return fmt.Errorf("%w: custom roles have no template", ErrInvalidRole)
	}
	return ValidateRole(r)
}

// ValidateRoleDelete checks that r may be deleted: only custom roles, and
// only when no member or token holds it (holders is that count).
func ValidateRoleDelete(r Role, holders int) error {
	if r.Template == TemplateOwner {
		return ErrOwnerRoleLocked
	}
	if r.Template != "" {
		return ErrBuiltInRole
	}
	if holders > 0 {
		return ErrRoleInUse
	}
	return nil
}

// CanAdminister reports whether r holds every lockout permission.
func CanAdminister(r Role) bool {
	for _, p := range LockoutPermissions {
		if !Allow(r, p, "") {
			return false
		}
	}
	return true
}

// ValidateMembers is the lockout guard for membership changes: given the
// team's roles by ID and the role ID of every member after the change, at
// least one member must hold a role that can administer the team.
func ValidateMembers(roles map[string]Role, memberRoleIDs []string) error {
	for _, id := range memberRoleIDs {
		if r, ok := roles[id]; ok && CanAdminister(r) {
			return nil
		}
	}
	return ErrLastAdmin
}
