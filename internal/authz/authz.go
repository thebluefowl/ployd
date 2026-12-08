// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package authz is Ployd's team role-based access control (main tab,
// "Roles and permissions"): the permissions, the default role templates,
// the check every API handler makes (Allow), the no-escalation rule
// (CanGrant) and the guard that keeps a team manageable (ValidateMembers).
//
// Who can deploy is decided by permissions, not by a fixed role (decided
// 2026-12-08: "RBAC should control who can deploy"). A role is a named set
// of permissions on a team; a membership points at one role and may limit
// it to some of the team's projects.
//
// The permissions and the templates are not written here: they are loaded
// from contracts/permissions.yaml, the single source that openapi.yaml's
// x-ployd-permission values are checked against. permissions_gen.go only
// gives the names Go constants (make generate). The package does no I/O
// beyond reading that embedded file once.
package authz

//go:generate go run ./internal/gen

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"

	"github.com/thebluefowl/ployd/contracts"
)

// Permission is a stable string; it is stored in the database
// (roles.permissions) and sent in the API, so a name is never changed or
// reused.
type Permission string

// Environment is the environment kind a permission is for.
type Environment string

// Environment kinds of a permission.
const (
	EnvProduction Environment = "production"
	EnvPreview    Environment = "preview"
	EnvNone       Environment = "none"
)

// Info describes one permission.
type Info struct {
	Permission  Permission
	Description string
	Environment Environment
}

// Template names a default role template, or "custom" for a role made by a
// team.
type Template string

// The templates. Custom is a role's template value when it was not seeded
// from one of the three defaults.
const (
	TemplateOwner     Template = "owner"
	TemplateDeveloper Template = "developer"
	TemplateViewer    Template = "viewer"
	TemplateCustom    Template = "custom"
)

// Role is a team's role: a named set of permissions.
type Role struct {
	ID          string
	Name        string
	Template    Template
	Permissions []Permission
}

// Membership is what a user holds in a team: one role, optionally limited
// to some of the team's projects (empty ProjectIDs means every project).
type Membership struct {
	RoleID     string
	ProjectIDs []string
}

type fileDoc struct {
	Version     int `json:"version"`
	Permissions []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Environment string `json:"environment"`
	} `json:"permissions"`
	Templates []struct {
		Name        string   `json:"name"`
		DisplayName string   `json:"displayName"`
		Permissions []string `json:"permissions"`
	} `json:"templates"`
}

type model struct {
	catalogue []Info
	templates []Role
}

var load = sync.OnceValues(func() (model, error) {
	b, err := contracts.FS.ReadFile(contracts.Permissions)
	if err != nil {
		return model{}, err
	}
	return parse(b)
})

// parse reads permissions.yaml. It checks what the JSON Schema cannot: a
// production/preview permission is named <family>:<kind> and its family has
// both halves, names are unique, templates name known permissions.
func parse(b []byte) (model, error) {
	var d fileDoc
	if err := yaml.UnmarshalStrict(b, &d); err != nil {
		return model{}, fmt.Errorf("permissions.yaml: %w", err)
	}
	if d.Version != 1 {
		return model{}, fmt.Errorf("permissions.yaml: unknown version %d", d.Version)
	}
	var m model
	seen := map[Permission]bool{}
	for _, p := range d.Permissions {
		i := Info{Permission(p.Name), p.Description, Environment(p.Environment)}
		if p.Name == "" || p.Description == "" || seen[i.Permission] {
			return model{}, fmt.Errorf("permissions.yaml: bad or repeated permission %q", p.Name)
		}
		seen[i.Permission] = true
		switch i.Environment {
		case EnvProduction, EnvPreview:
			if !strings.HasSuffix(p.Name, ":"+p.Environment) {
				return model{}, fmt.Errorf("permissions.yaml: %s is for %s but not named <family>:%s", p.Name, p.Environment, p.Environment)
			}
		case EnvNone:
		default:
			return model{}, fmt.Errorf("permissions.yaml: %s: unknown environment %q", p.Name, p.Environment)
		}
		m.catalogue = append(m.catalogue, i)
	}
	for _, i := range m.catalogue {
		if f, ok := family(i); ok {
			for _, k := range []Environment{EnvProduction, EnvPreview} {
				if !seen[Permission(f+":"+string(k))] {
					return model{}, fmt.Errorf("permissions.yaml: family %s has no %s permission", f, k)
				}
			}
		}
	}
	for _, t := range d.Templates {
		r := Role{Name: t.DisplayName, Template: Template(t.Name)}
		for _, p := range t.Permissions {
			r.Permissions = append(r.Permissions, Permission(p))
		}
		if !slices.Contains(defaultTemplates, r.Template) {
			return model{}, fmt.Errorf("permissions.yaml: unknown template %q", t.Name)
		}
		if err := validPermissions(seen, r.Permissions); err != nil {
			return model{}, fmt.Errorf("permissions.yaml: template %s: %w", t.Name, err)
		}
		m.templates = append(m.templates, r)
	}
	for _, t := range defaultTemplates {
		if !slices.ContainsFunc(m.templates, func(r Role) bool { return r.Template == t }) {
			return model{}, fmt.Errorf("permissions.yaml: template %s missing", t)
		}
	}
	return m, nil
}

func mustLoad() model {
	m, err := load()
	if err != nil {
		// The file is embedded and checked by the tests; failing here means
		// a broken build.
		panic(err)
	}
	return m
}

var defaultTemplates = []Template{TemplateOwner, TemplateDeveloper, TemplateViewer}

func family(i Info) (string, bool) {
	if i.Environment == EnvNone {
		return "", false
	}
	return strings.TrimSuffix(string(i.Permission), ":"+string(i.Environment)), true
}

// Catalogue returns every permission in the order of permissions.yaml.
func Catalogue() []Info { return slices.Clone(mustLoad().catalogue) }

// Lookup returns a permission's entry.
func Lookup(p Permission) (Info, bool) {
	for _, i := range mustLoad().catalogue {
		if i.Permission == p {
			return i, true
		}
	}
	return Info{}, false
}

// Families lists the permission families split by environment (deploy,
// rollback, secrets), in catalogue order.
func Families() []string {
	var out []string
	for _, i := range mustLoad().catalogue {
		if f, ok := family(i); ok && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// Templates lists the three default templates in seeding order.
func Templates() []Template { return slices.Clone(defaultTemplates) }

// TemplateRole returns the role a new team is seeded with for t.
func TemplateRole(t Template) (Role, bool) {
	for _, r := range mustLoad().templates {
		if r.Template == t {
			r.Permissions = slices.Clone(r.Permissions)
			return r, true
		}
	}
	return Role{}, false
}

// Action is an environment-dependent action.
type Action string

// The actions whose permission depends on the target environment.
const (
	ActionDeploy   Action = "deploy"
	ActionRollback Action = "rollback"
	ActionSecrets  Action = "secrets"
)

// ErrUnknownEnvironment is returned by ForEnvironment for an environment
// kind or env var scope it cannot place.
var ErrUnknownEnvironment = errors.New("unknown environment kind")

// ForEnvironment returns the permission an action needs on an environment
// of kind envKind: "production" or "preview", or an env var scope, where
// "branch:<name>" is covered by the preview permission. Anything else is an
// error, so a caller fails closed.
func ForEnvironment(a Action, envKind string) (Permission, error) {
	var k Environment
	switch {
	case envKind == string(EnvProduction):
		k = EnvProduction
	case envKind == string(EnvPreview), strings.HasPrefix(envKind, "branch:") && len(envKind) > len("branch:"):
		k = EnvPreview
	default:
		return "", fmt.Errorf("%w %q", ErrUnknownEnvironment, envKind)
	}
	p := Permission(string(a) + ":" + string(k))
	if _, ok := Lookup(p); !ok {
		return "", fmt.Errorf("no permission %s", p)
	}
	return p, nil
}

// Allow reports whether a membership whose role holds perms, limited to
// projectIDs (empty: every project), may use p on projectID. projectID is
// empty for a team-level action (project:create, members:manage,
// roles:manage, reading the team): a membership limited to some projects
// may only view at team level, so a contractor scoped to one app cannot
// manage the team. Unknown permissions are never allowed.
func Allow(perms []Permission, projectIDs []string, p Permission, projectID string) bool {
	if _, ok := Lookup(p); !ok || !slices.Contains(perms, p) {
		return false
	}
	if len(projectIDs) == 0 {
		return true
	}
	if projectID == "" {
		return p == View
	}
	return slices.Contains(projectIDs, projectID)
}

// Errors returned by the validators. The API maps ErrEscalation to
// `forbidden`, ErrLastRoleManager to `last_owner`, ErrRoleInUse to
// `role_in_use` and ErrInvalidRole to `bad_request`.
var (
	ErrInvalidRole     = errors.New("invalid role")
	ErrEscalation      = errors.New("cannot grant a permission you do not hold")
	ErrLastRoleManager = errors.New("the team would have no member with roles:manage")
	ErrRoleInUse       = errors.New("the role is held by a member or token")
)

// CanGrant enforces "nobody can grant a permission they don't hold": every
// requested permission must be in granter. It applies to assigning a role
// to a member or token and to adding permissions to a role.
func CanGrant(granter, requested []Permission) error {
	var missing []string
	for _, p := range requested {
		if !slices.Contains(granter, p) && !slices.Contains(missing, string(p)) {
			missing = append(missing, string(p))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrEscalation, strings.Join(missing, ", "))
	}
	return nil
}

func validPermissions(known map[Permission]bool, ps []Permission) error {
	seen := map[Permission]bool{}
	for _, p := range ps {
		if !known[p] {
			return fmt.Errorf("%w: unknown permission %q", ErrInvalidRole, p)
		}
		if seen[p] {
			return fmt.Errorf("%w: %s listed twice", ErrInvalidRole, p)
		}
		seen[p] = true
	}
	return nil
}

// ValidateRole checks a role's shape: a name of 1 to 100 characters, a
// known template (custom for a role a team made) and known permissions,
// each once.
func ValidateRole(r Role) error {
	if strings.TrimSpace(r.Name) == "" || len(r.Name) > 100 {
		return fmt.Errorf("%w: name must be 1 to 100 characters", ErrInvalidRole)
	}
	if r.Template != TemplateCustom && !slices.Contains(defaultTemplates, r.Template) {
		return fmt.Errorf("%w: unknown template %q", ErrInvalidRole, r.Template)
	}
	known := map[Permission]bool{}
	for _, i := range mustLoad().catalogue {
		known[i.Permission] = true
	}
	return validPermissions(known, r.Permissions)
}

// ValidateRoleCreate checks a new custom role made by a member holding
// granter: valid, template custom, and no permission the creator lacks.
func ValidateRoleCreate(granter []Permission, r Role) error {
	if r.Template != TemplateCustom {
		return fmt.Errorf("%w: a new role is custom", ErrInvalidRole)
	}
	if err := ValidateRole(r); err != nil {
		return err
	}
	return CanGrant(granter, r.Permissions)
}

// ValidateRoleEdit checks an edit of before into after by a member holding
// granter: after is valid, its template is unchanged, every permission it
// adds is one the editor holds, and the team keeps a member with
// roles:manage (roles is every role of the team by ID before the edit,
// members every membership).
func ValidateRoleEdit(granter []Permission, before, after Role, roles map[string]Role, members []Membership) error {
	if err := ValidateRole(after); err != nil {
		return err
	}
	if before.Template != after.Template {
		return fmt.Errorf("%w: a role's template cannot change", ErrInvalidRole)
	}
	var added []Permission
	for _, p := range after.Permissions {
		if !slices.Contains(before.Permissions, p) {
			added = append(added, p)
		}
	}
	if err := CanGrant(granter, added); err != nil {
		return err
	}
	next := make(map[string]Role, len(roles))
	for id, r := range roles {
		next[id] = r
	}
	next[before.ID] = after
	return ValidateMembers(next, members)
}

// ValidateRoleDelete checks that a role may be deleted: nobody (member or
// token) holds it; holders is that count.
func ValidateRoleDelete(holders int) error {
	if holders > 0 {
		return ErrRoleInUse
	}
	return nil
}

// ValidateMembers is the guard for every membership or role change: given
// the team's roles by ID and every membership after the change, at least
// one member must hold roles:manage for the whole team (a membership
// limited to some projects cannot manage roles).
func ValidateMembers(roles map[string]Role, members []Membership) error {
	for _, m := range members {
		if r, ok := roles[m.RoleID]; ok && Allow(r.Permissions, m.ProjectIDs, RolesManage, "") {
			return nil
		}
	}
	return ErrLastRoleManager
}
