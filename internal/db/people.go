// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"errors"
	"time"
)

// User is a person who can sign in.
type User struct {
	ID             string  `db:"id"`
	Email          *string `db:"email"`
	Name           string  `db:"name"`
	GithubLogin    *string `db:"github_login"`
	AvatarURL      *string `db:"avatar_url"`
	IsInstallAdmin bool    `db:"is_install_admin"`
	// OIDCIssuer and OIDCSubject identify an account that signed in with
	// OIDC (WP-18a); both or neither are set.
	OIDCIssuer  *string   `db:"oidc_issuer"`
	OIDCSubject *string   `db:"oidc_subject"`
	CreatedAt   time.Time `db:"created_at"`
	UpdatedAt   time.Time `db:"updated_at"`
}

// UserRepo stores users.
type UserRepo struct{ base }

// Create inserts u; an empty ID gets a new one.
func (r *UserRepo) Create(ctx context.Context, u User) (User, error) {
	return one[User](ctx, r.db, insertSQL("users",
		[]string{"id", "email", "name", "github_login", "avatar_url", "is_install_admin", "oidc_issuer", "oidc_subject"},
		colsOf[User]()),
		idOr(u.ID, PrefixUser), u.Email, u.Name, u.GithubLogin, u.AvatarURL, u.IsInstallAdmin, u.OIDCIssuer, u.OIDCSubject)
}

// Get returns the user with id.
func (r *UserRepo) Get(ctx context.Context, id string) (User, error) {
	return one[User](ctx, r.db, `SELECT `+colsOf[User]()+` FROM users WHERE id = $1`, id)
}

// GetByEmail finds a user by email, ignoring case.
func (r *UserRepo) GetByEmail(ctx context.Context, email string) (User, error) {
	return one[User](ctx, r.db, `SELECT `+colsOf[User]()+` FROM users WHERE lower(email) = lower($1)`, email)
}

// GetByGithubLogin finds a user by GitHub login, ignoring case.
func (r *UserRepo) GetByGithubLogin(ctx context.Context, login string) (User, error) {
	return one[User](ctx, r.db, `SELECT `+colsOf[User]()+` FROM users WHERE lower(github_login) = lower($1)`, login)
}

// GetByOIDC finds the user an OIDC issuer and subject identify.
func (r *UserRepo) GetByOIDC(ctx context.Context, issuer, subject string) (User, error) {
	return one[User](ctx, r.db, `SELECT `+colsOf[User]()+` FROM users WHERE oidc_issuer = $1 AND oidc_subject = $2`,
		issuer, subject)
}

// Update writes u's mutable fields.
func (r *UserRepo) Update(ctx context.Context, u User) (User, error) {
	return one[User](ctx, r.db, `UPDATE users SET email = $2, name = $3, github_login = $4, avatar_url = $5,
		is_install_admin = $6, oidc_issuer = $7, oidc_subject = $8, updated_at = now() WHERE id = $1 RETURNING `+colsOf[User](),
		u.ID, u.Email, u.Name, u.GithubLogin, u.AvatarURL, u.IsInstallAdmin, u.OIDCIssuer, u.OIDCSubject)
}

// Delete removes a user and their memberships.
func (r *UserRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM users WHERE id = $1`, id)
}

// Team owns projects; its workloads run in Namespace.
type Team struct {
	ID        string         `db:"id"`
	Slug      string         `db:"slug"`
	Name      string         `db:"name"`
	Namespace string         `db:"namespace"`
	Quota     map[string]any `db:"quota"`
	CreatedAt time.Time      `db:"created_at"`
	UpdatedAt time.Time      `db:"updated_at"`
}

// TeamRepo stores teams. Seeding a new team's roles from the built-in
// templates is the caller's job (internal/authz owns the templates): create
// the team and its roles in one WithTx.
type TeamRepo struct{ base }

// Create inserts t; an empty ID gets a new one and an empty Namespace
// becomes "ployd-t-<slug>".
func (r *TeamRepo) Create(ctx context.Context, t Team) (Team, error) {
	if t.Namespace == "" {
		t.Namespace = "ployd-t-" + t.Slug
	}
	if t.Quota == nil {
		t.Quota = map[string]any{}
	}
	return one[Team](ctx, r.db, insertSQL("teams", []string{"id", "slug", "name", "namespace", "quota"}, colsOf[Team]()),
		idOr(t.ID, PrefixTeam), t.Slug, t.Name, t.Namespace, t.Quota)
}

// Get returns the team with id.
func (r *TeamRepo) Get(ctx context.Context, id string) (Team, error) {
	return one[Team](ctx, r.db, `SELECT `+colsOf[Team]()+` FROM teams WHERE id = $1`, id)
}

// GetBySlug returns the team with slug.
func (r *TeamRepo) GetBySlug(ctx context.Context, slug string) (Team, error) {
	return one[Team](ctx, r.db, `SELECT `+colsOf[Team]()+` FROM teams WHERE slug = $1`, slug)
}

// ListForUser lists the teams userID is a member of, by slug.
func (r *TeamRepo) ListForUser(ctx context.Context, userID string) ([]Team, error) {
	return many[Team](ctx, r.db, `SELECT `+prefixed("t", colsOf[Team]())+` FROM teams t
		JOIN memberships m ON m.team_id = t.id WHERE m.user_id = $1 ORDER BY t.slug`, userID)
}

// List returns a page of every team, newest first.
func (r *TeamRepo) List(ctx context.Context, p Page) ([]Team, string, error) {
	l := p.limit()
	items, err := many[Team](ctx, r.db, `SELECT `+colsOf[Team]()+` FROM teams
		WHERE ($1 = '' OR id < $1) ORDER BY id DESC LIMIT $2`, p.After, l)
	return items, next(items, l, func(t Team) string { return t.ID }), err
}

// Update writes the team's name and quota.
func (r *TeamRepo) Update(ctx context.Context, t Team) (Team, error) {
	if t.Quota == nil {
		t.Quota = map[string]any{}
	}
	return one[Team](ctx, r.db, `UPDATE teams SET name = $2, quota = $3, updated_at = now()
		WHERE id = $1 RETURNING `+colsOf[Team](), t.ID, t.Name, t.Quota)
}

// Delete removes a team. It fails with ErrReferenced while it has projects.
func (r *TeamRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM teams WHERE id = $1`, id)
}

// Role is a named set of permissions in one team. Permissions are names
// from contracts/permissions.yaml; the database stores them as data and
// internal/authz decides what they mean. Template is "owner", "developer"
// or "viewer" for a role seeded from a default, "custom" otherwise.
type Role struct {
	ID          string    `db:"id"`
	TeamID      string    `db:"team_id"`
	Name        string    `db:"name"`
	Template    string    `db:"template"`
	Permissions []string  `db:"permissions"`
	CreatedAt   time.Time `db:"created_at"`
	UpdatedAt   time.Time `db:"updated_at"`
}

// TemplateCustom is the Template of a role a team made.
const TemplateCustom = "custom"

// RoleRepo stores roles.
type RoleRepo struct{ base }

func normRole(role Role) Role {
	if role.Template == "" {
		role.Template = TemplateCustom
	}
	if role.Permissions == nil {
		role.Permissions = []string{}
	}
	return role
}

// Create inserts role; an empty ID gets a new one and an empty Template is
// custom.
func (r *RoleRepo) Create(ctx context.Context, role Role) (Role, error) {
	role = normRole(role)
	return one[Role](ctx, r.db, insertSQL("roles", []string{"id", "team_id", "name", "template", "permissions"}, colsOf[Role]()),
		idOr(role.ID, PrefixRole), role.TeamID, role.Name, role.Template, role.Permissions)
}

// Get returns the role with id.
func (r *RoleRepo) Get(ctx context.Context, id string) (Role, error) {
	return one[Role](ctx, r.db, `SELECT `+colsOf[Role]()+` FROM roles WHERE id = $1`, id)
}

// GetByTemplate returns a team's role seeded from the default template.
func (r *RoleRepo) GetByTemplate(ctx context.Context, teamID, template string) (Role, error) {
	return one[Role](ctx, r.db, `SELECT `+colsOf[Role]()+` FROM roles WHERE team_id = $1 AND template = $2
		AND template <> 'custom'`, teamID, template)
}

// ListByTeam lists a team's roles: the defaults (owner, developer, viewer),
// then custom roles by name.
func (r *RoleRepo) ListByTeam(ctx context.Context, teamID string) ([]Role, error) {
	return many[Role](ctx, r.db, `SELECT `+colsOf[Role]()+` FROM roles WHERE team_id = $1
		ORDER BY array_position(ARRAY['owner', 'developer', 'viewer', 'custom'], template), name`, teamID)
}

// Update writes the role's name and permissions (the template never
// changes).
func (r *RoleRepo) Update(ctx context.Context, role Role) (Role, error) {
	role = normRole(role)
	return one[Role](ctx, r.db, `UPDATE roles SET name = $2, permissions = $3, updated_at = now()
		WHERE id = $1 RETURNING `+colsOf[Role](), role.ID, role.Name, role.Permissions)
}

// Delete removes a role. A role still held by a member or token fails with
// ErrReferenced.
func (r *RoleRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM roles WHERE id = $1`, id)
}

// Membership gives a user one role in a team, limited to ProjectIDs
// (empty: every project of the team).
type Membership struct {
	UserID     string    `db:"user_id"`
	TeamID     string    `db:"team_id"`
	RoleID     string    `db:"role_id"`
	ProjectIDs []string  `db:"project_ids"`
	CreatedAt  time.Time `db:"created_at"`
	UpdatedAt  time.Time `db:"updated_at"`
}

// Member is a membership with its user and role, for member lists and
// authorization.
type Member struct {
	User       User
	Role       Role
	ProjectIDs []string
}

func normIDs(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

// MembershipRepo stores memberships.
type MembershipRepo struct{ base }

// Add makes userID a member of teamID with roleID (a role of that team,
// else ErrReferenced), limited to projectIDs (nil or empty: every project).
// A second Add for the same user and team is ErrConflict; use SetRole.
func (r *MembershipRepo) Add(ctx context.Context, userID, teamID, roleID string, projectIDs []string) (Membership, error) {
	return one[Membership](ctx, r.db, insertSQL("memberships", []string{"user_id", "team_id", "role_id", "project_ids"}, colsOf[Membership]()),
		userID, teamID, roleID, normIDs(projectIDs))
}

// Get returns userID's membership of teamID.
func (r *MembershipRepo) Get(ctx context.Context, userID, teamID string) (Membership, error) {
	return one[Membership](ctx, r.db, `SELECT `+colsOf[Membership]()+` FROM memberships WHERE user_id = $1 AND team_id = $2`, userID, teamID)
}

// GetMember returns userID's membership of teamID with the role's
// permissions.
func (r *MembershipRepo) GetMember(ctx context.Context, userID, teamID string) (Member, error) {
	ms, err := r.members(ctx, `WHERE m.user_id = $1 AND m.team_id = $2`, userID, teamID)
	if err != nil {
		return Member{}, err
	}
	if len(ms) == 0 {
		return Member{}, ErrNotFound
	}
	return ms[0], nil
}

// ListByTeam lists a team's members with their roles, by user name.
func (r *MembershipRepo) ListByTeam(ctx context.Context, teamID string) ([]Member, error) {
	return r.members(ctx, `WHERE m.team_id = $1`, teamID)
}

// ListByUser lists userID's memberships.
func (r *MembershipRepo) ListByUser(ctx context.Context, userID string) ([]Membership, error) {
	return many[Membership](ctx, r.db, `SELECT `+colsOf[Membership]()+` FROM memberships WHERE user_id = $1 ORDER BY team_id`, userID)
}

func (r *MembershipRepo) members(ctx context.Context, where string, args ...any) ([]Member, error) {
	rows, err := r.db.Query(ctx, `SELECT u.id, u.email, u.name, u.github_login, u.avatar_url, u.is_install_admin,
		u.created_at, u.updated_at, ro.id, ro.team_id, ro.name, ro.template, ro.permissions, ro.created_at, ro.updated_at,
		m.project_ids
		FROM memberships m JOIN users u ON u.id = m.user_id JOIN roles ro ON ro.id = m.role_id `+where+`
		ORDER BY u.name, u.id`, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		u, ro := &m.User, &m.Role
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.GithubLogin, &u.AvatarURL, &u.IsInstallAdmin,
			&u.CreatedAt, &u.UpdatedAt, &ro.ID, &ro.TeamID, &ro.Name, &ro.Template, &ro.Permissions,
			&ro.CreatedAt, &ro.UpdatedAt, &m.ProjectIDs); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, m)
	}
	return out, mapErr(rows.Err())
}

// SetRole changes a member's role and project list (nil or empty: every
// project).
func (r *MembershipRepo) SetRole(ctx context.Context, userID, teamID, roleID string, projectIDs []string) (Membership, error) {
	return one[Membership](ctx, r.db, `UPDATE memberships SET role_id = $3, project_ids = $4, updated_at = now()
		WHERE user_id = $1 AND team_id = $2 RETURNING `+colsOf[Membership](), userID, teamID, roleID, normIDs(projectIDs))
}

// Remove takes userID out of teamID.
func (r *MembershipRepo) Remove(ctx context.Context, userID, teamID string) error {
	return execOne(ctx, r.db, `DELETE FROM memberships WHERE user_id = $1 AND team_id = $2`, userID, teamID)
}

// CountByRole counts the members holding roleID (lockout checks).
func (r *MembershipRepo) CountByRole(ctx context.Context, roleID string) (int, error) {
	var n int
	err := r.db.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE role_id = $1`, roleID).Scan(&n)
	return n, mapErr(err)
}

// APIToken is a team API token. Hash is a hash of the secret (the caller
// picks the hash, e.g. SHA-256); the secret itself is never stored.
type APIToken struct {
	ID         string     `db:"id"`
	TeamID     string     `db:"team_id"`
	Name       string     `db:"name"`
	Prefix     string     `db:"prefix"`
	Hash       []byte     `db:"hash"`
	RoleID     string     `db:"role_id"`
	CreatedBy  *string    `db:"created_by"`
	CreatedAt  time.Time  `db:"created_at"`
	LastUsedAt *time.Time `db:"last_used_at"`
	ExpiresAt  *time.Time `db:"expires_at"`
}

// TokenRepo stores API tokens.
type TokenRepo struct{ base }

// Create inserts t; an empty ID gets a new one.
func (r *TokenRepo) Create(ctx context.Context, t APIToken) (APIToken, error) {
	return one[APIToken](ctx, r.db, insertSQL("api_tokens",
		[]string{"id", "team_id", "name", "prefix", "hash", "role_id", "created_by", "expires_at"}, colsOf[APIToken]()),
		idOr(t.ID, PrefixToken), t.TeamID, t.Name, t.Prefix, t.Hash, t.RoleID, t.CreatedBy, t.ExpiresAt)
}

// Get returns the token with id.
func (r *TokenRepo) Get(ctx context.Context, id string) (APIToken, error) {
	return one[APIToken](ctx, r.db, `SELECT `+colsOf[APIToken]()+` FROM api_tokens WHERE id = $1`, id)
}

// GetByHash finds the token whose secret hashes to hash. Expiry is the
// caller's check.
func (r *TokenRepo) GetByHash(ctx context.Context, hash []byte) (APIToken, error) {
	return one[APIToken](ctx, r.db, `SELECT `+colsOf[APIToken]()+` FROM api_tokens WHERE hash = $1`, hash)
}

// ListByTeam lists a team's tokens, newest first.
func (r *TokenRepo) ListByTeam(ctx context.Context, teamID string) ([]APIToken, error) {
	return many[APIToken](ctx, r.db, `SELECT `+colsOf[APIToken]()+` FROM api_tokens WHERE team_id = $1 ORDER BY id DESC`, teamID)
}

// Touch records that the token was used at.
func (r *TokenRepo) Touch(ctx context.Context, id string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE api_tokens SET last_used_at = $2 WHERE id = $1`, id, at)
}

// Delete revokes a token.
func (r *TokenRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM api_tokens WHERE id = $1`, id)
}

// SignInRules says who may sign in (contracts: SignInRules).
type SignInRules struct {
	GithubOrganizations []string `json:"githubOrganizations,omitempty"`
	OIDCGroups          []string `json:"oidcGroups,omitempty"`
	InvitedEmails       []string `json:"invitedEmails,omitempty"`
}

// InstallSettings is the singleton row of install-wide settings, mirrored
// to the PloydConfig CR. OIDCClientSecret is sealed in the table.
type InstallSettings struct {
	MainDomain         *string        `db:"main_domain"`
	PreviewDomain      *string        `db:"preview_domain"`
	MaxPreviews        int            `db:"max_previews"`
	PreviewIdleMinutes int            `db:"preview_idle_minutes"`
	PreviewWhenFull    string         `db:"preview_when_full"`
	SignIn             SignInRules    `db:"sign_in"`
	OIDC               map[string]any `db:"oidc"`
	OIDCClientSecret   string         `db:"-"`
	UpdatedAt          time.Time      `db:"updated_at"`
}

// DefaultInstallSettings are the settings before anyone saved any.
func DefaultInstallSettings() InstallSettings {
	return InstallSettings{MaxPreviews: 10, PreviewIdleMinutes: 15, PreviewWhenFull: "sleep_lru", OIDC: map[string]any{}}
}

// SettingsRepo stores the install settings.
type SettingsRepo struct{ base }

const oidcSecretAAD = "install_settings.oidc_client_secret"

// Get returns the settings, or the defaults when none were saved. The OIDC
// client secret is decrypted.
func (r *SettingsRepo) Get(ctx context.Context) (InstallSettings, error) {
	type row struct {
		InstallSettings
		Sealed []byte `db:"oidc_client_secret_encrypted"`
	}
	v, err := one[row](ctx, r.db, `SELECT `+colsOf[InstallSettings]()+`, oidc_client_secret_encrypted FROM install_settings`)
	if errors.Is(err, ErrNotFound) {
		return DefaultInstallSettings(), nil
	}
	if err != nil {
		return InstallSettings{}, err
	}
	s := v.InstallSettings
	if v.Sealed != nil {
		pt, err := r.open(ctx, v.Sealed, oidcSecretAAD)
		if err != nil {
			return InstallSettings{}, err
		}
		s.OIDCClientSecret = pt
	}
	return s, nil
}

// Put saves s (creating the row on first save).
func (r *SettingsRepo) Put(ctx context.Context, s InstallSettings) (InstallSettings, error) {
	var sealed []byte
	if s.OIDCClientSecret != "" {
		var err error
		if sealed, err = r.seal(ctx, s.OIDCClientSecret, oidcSecretAAD); err != nil {
			return InstallSettings{}, err
		}
	}
	if s.OIDC == nil {
		s.OIDC = map[string]any{}
	}
	out, err := one[InstallSettings](ctx, r.db, `INSERT INTO install_settings (id, main_domain, preview_domain, max_previews,
		preview_idle_minutes, preview_when_full, sign_in, oidc, oidc_client_secret_encrypted)
		VALUES (true, $1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO UPDATE SET main_domain = $1, preview_domain = $2, max_previews = $3,
		preview_idle_minutes = $4, preview_when_full = $5, sign_in = $6, oidc = $7,
		oidc_client_secret_encrypted = $8, updated_at = now()
		RETURNING `+colsOf[InstallSettings](),
		s.MainDomain, s.PreviewDomain, s.MaxPreviews, s.PreviewIdleMinutes, s.PreviewWhenFull, s.SignIn, s.OIDC, sealed)
	out.OIDCClientSecret = s.OIDCClientSecret
	return out, err
}
