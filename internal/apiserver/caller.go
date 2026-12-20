// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
)

// SessionCookie is the dashboard session cookie (openapi.yaml securitySchemes).
const SessionCookie = "ployd_session"

// Membership is what a caller holds in one team.
type Membership struct {
	Team       db.Team
	Role       db.Role
	ProjectIDs []string
}

// Caller is the authenticated principal of a request: a signed-in user
// (session cookie) or an API token. A token acts only in its own team,
// with its role.
type Caller struct {
	// User is the signed-in user; for a token, the user who created it
	// (zero when none).
	User db.User
	// Token is set when the request used a team API token.
	Token *db.APIToken
	// Personal is set when the request used a personal API token (WP-18b):
	// User is its owner, acting with their own roles, limited to the
	// token's teams when it names some.
	Personal *db.UserToken
	// Workflow is set when a workflow step acts (WP-25 b): the caller is the
	// workflow, with no user behind it.
	Workflow string
	// PlatformAdmin users (PloydConfig spec.platformAdmins, or a user
	// marked is_install_admin, e.g. the dev bootstrap admin) have implicit
	// full access to every team; their writes there are audited.
	PlatformAdmin bool
	// Memberships by team id.
	Memberships map[string]Membership
}

type callerKey struct{}

// CallerFrom returns the request's caller, set by the guard on every
// operation that is not public.
func CallerFrom(ctx context.Context) (*Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(*Caller)
	return c, ok && c != nil
}

// WithCaller returns ctx carrying c (for tests of handlers that read it).
func WithCaller(ctx context.Context, c *Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// Permissions lists what c's role grants in teamID (nil: no membership).
func (c *Caller) Permissions(teamID string) []authz.Permission {
	m, ok := c.Memberships[teamID]
	if !ok {
		return nil
	}
	ps := make([]authz.Permission, len(m.Role.Permissions))
	for i, p := range m.Role.Permissions {
		ps[i] = authz.Permission(p)
	}
	return ps
}

// member reports whether c's own role (not platform admin) allows p.
func (c *Caller) member(p authz.Permission, teamID, projectID string) bool {
	m, ok := c.Memberships[teamID]
	if !ok {
		return false
	}
	return authz.Allow(c.Permissions(teamID), m.ProjectIDs, p, projectID)
}

// Allowed reports whether c may use permission p on projectID of teamID
// (projectID empty for a team-level action).
func (c *Caller) Allowed(p authz.Permission, teamID, projectID string) bool {
	return c.PlatformAdmin || c.member(p, teamID, projectID)
}

// AllowedAnyTeam reports whether c holds p at team level in some team.
func (c *Caller) AllowedAnyTeam(p authz.Permission) bool {
	if c.PlatformAdmin {
		return true
	}
	for id := range c.Memberships {
		if c.member(p, id, "") {
			return true
		}
	}
	return false
}

// Actor is c as an event actor.
func (c *Caller) Actor() db.EventActor {
	if c.Workflow != "" {
		return db.EventActor{Type: "workflow", ID: c.Workflow}
	}
	if c.Token != nil {
		id := c.Token.ID
		if c.User.ID != "" {
			id = c.User.ID
		}
		return db.EventActor{Type: "user", ID: id, Name: "token " + c.Token.Name}
	}
	return db.EventActor{Type: "user", ID: c.User.ID, Name: c.User.Name}
}

// ActorID is the id recorded as created_by / updated_by / triggered_by.
func (c *Caller) ActorID() string {
	if c.User.ID != "" {
		return c.User.ID
	}
	if c.Token != nil {
		return c.Token.ID
	}
	return ""
}

func hashSecret(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func randomSecret(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

var errUnauthenticated = errors.New("not signed in")

// authenticate resolves the request's bearer token or session cookie.
func (s *Server) authenticate(r *http.Request) (*Caller, error) {
	ctx := r.Context()
	now := s.now()
	if h := r.Header.Get("Authorization"); h != "" {
		tok, ok := strings.CutPrefix(h, "Bearer ")
		if !ok || tok == "" {
			return nil, errUnauthenticated
		}
		return s.tokenCaller(ctx, tok, now)
	}
	ck, err := r.Cookie(SessionCookie)
	if err != nil || ck.Value == "" {
		return nil, errUnauthenticated
	}
	sess, err := s.store.Sessions().GetValid(ctx, hashSecret(ck.Value), now)
	if errors.Is(err, db.ErrNotFound) {
		return nil, errUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	if now.Sub(sess.LastSeenAt) > 5*time.Minute {
		_ = s.store.Sessions().Touch(ctx, sess.Hash, now, now.Add(s.cfg.SessionTTL))
	}
	u, err := s.store.Users.Get(ctx, sess.UserID)
	if err != nil {
		return nil, err
	}
	return s.userCaller(ctx, u)
}

func (s *Server) tokenCaller(ctx context.Context, secret string, now time.Time) (*Caller, error) {
	t, err := s.store.Tokens.GetByHash(ctx, hashSecret(secret))
	if errors.Is(err, db.ErrNotFound) {
		return s.personalCaller(ctx, secret, now)
	}
	if err != nil {
		return nil, err
	}
	if t.ExpiresAt != nil && !now.Before(*t.ExpiresAt) {
		return nil, errUnauthenticated
	}
	team, err := s.store.Teams.Get(ctx, t.TeamID)
	if err != nil {
		return nil, err
	}
	role, err := s.store.Roles.Get(ctx, t.RoleID)
	if err != nil {
		return nil, err
	}
	c := &Caller{Token: &t, Memberships: map[string]Membership{t.TeamID: {Team: team, Role: role}}}
	if t.CreatedBy != nil {
		if u, err := s.store.Users.Get(ctx, *t.CreatedBy); err == nil {
			c.User = u
		}
	}
	if t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) > time.Minute {
		_ = s.store.Tokens.Touch(ctx, t.ID, now)
	}
	return c, nil
}

// personalCaller resolves a personal API token: its owner's memberships,
// read now (so a role change or removal applies on the next request),
// limited to the token's teams. A token limited to some teams is not a
// platform admin's.
func (s *Server) personalCaller(ctx context.Context, secret string, now time.Time) (*Caller, error) {
	repo := s.store.UserTokens()
	t, err := repo.GetByHash(ctx, hashSecret(secret))
	if errors.Is(err, db.ErrNotFound) {
		return nil, errUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	if t.ExpiresAt != nil && !now.Before(*t.ExpiresAt) {
		return nil, errUnauthenticated
	}
	u, err := s.store.Users.Get(ctx, t.UserID)
	if err != nil {
		return nil, err
	}
	c, err := s.userCaller(ctx, u)
	if err != nil {
		return nil, err
	}
	c.Personal = &t
	if len(t.TeamIDs) > 0 {
		c.PlatformAdmin = false
		for id := range c.Memberships {
			if !slices.Contains(t.TeamIDs, id) {
				delete(c.Memberships, id)
			}
		}
	}
	if t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) > time.Minute {
		_ = repo.Touch(ctx, t.ID, now)
	}
	return c, nil
}

// userCaller loads u's memberships and platform-admin standing.
func (s *Server) userCaller(ctx context.Context, u db.User) (*Caller, error) {
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		return nil, err
	}
	c := &Caller{User: u, Memberships: map[string]Membership{},
		PlatformAdmin: u.IsInstallAdmin || info.IsPlatformAdmin(deref(u.Email), deref(u.GithubLogin))}
	ms, err := s.store.Memberships.ListByUser(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		team, err := s.store.Teams.Get(ctx, m.TeamID)
		if err != nil {
			return nil, err
		}
		role, err := s.store.Roles.Get(ctx, m.RoleID)
		if err != nil {
			return nil, err
		}
		c.Memberships[m.TeamID] = Membership{Team: team, Role: role, ProjectIDs: m.ProjectIDs}
	}
	return c, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
