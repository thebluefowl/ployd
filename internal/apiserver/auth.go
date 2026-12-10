// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
)

// stateCookie holds the OAuth state and where to return, for ten minutes.
const stateCookie = "ployd_oauth_state"

// DefaultTeamSlug is the one team every user joins on first sign-in
// (Phase 1 has one default team; WP-18 adds more).
const DefaultTeamSlug = "default"

func (s *Server) callbackURL(r *http.Request) string {
	base := strings.TrimRight(s.cfg.PublicURL, "/")
	if base == "" {
		scheme := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	return base + BasePath + "/auth/github/callback"
}

// safeRedirect keeps a redirect on the dashboard: a relative path only.
func safeRedirect(p string) string {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n") {
		return "/"
	}
	return p
}

func (s *Server) cookie(name, value string, maxAge int, path string) *http.Cookie {
	//nolint:gosec // Secure is on unless an operator runs plain-HTTP dev (InsecureCookies)
	return &http.Cookie{Name: name, Value: value, Path: path, MaxAge: maxAge, HttpOnly: true,
		Secure: !s.cfg.InsecureCookies, SameSite: http.SameSiteLaxMode}
}

// GithubLogin implements GET /auth/github/login: redirect to GitHub.
func (s *Server) GithubLogin(w http.ResponseWriter, r *http.Request, params apiv1.GithubLoginParams) {
	state := randomSecret("")
	back := base64.RawURLEncoding.EncodeToString([]byte(safeRedirect(deref(params.RedirectTo))))
	http.SetCookie(w, s.cookie(stateCookie, state+"."+back, 600, BasePath+"/auth"))
	//nolint:gosec // the target is GitHub's configured OAuth URL
	http.Redirect(w, r, s.gh.AuthorizeURL(state, s.callbackURL(r)), http.StatusFound)
}

// GithubCallback implements GET /auth/github/callback: check the state,
// exchange the code, apply the sign-in rules, start a session.
func (s *Server) GithubCallback(w http.ResponseWriter, r *http.Request, params apiv1.GithubCallbackParams) {
	ck, err := r.Cookie(stateCookie)
	http.SetCookie(w, s.cookie(stateCookie, "", -1, BasePath+"/auth"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "sign-in expired: start again")
		return
	}
	state, back, _ := strings.Cut(ck.Value, ".")
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(params.State)) != 1 {
		writeError(w, http.StatusBadRequest, "bad_request", "sign-in state does not match: start again")
		return
	}
	redirect := "/"
	if b, err := base64.RawURLEncoding.DecodeString(back); err == nil {
		redirect = safeRedirect(string(b))
	}
	ctx := r.Context()
	tok, err := s.gh.Exchange(ctx, params.Code, s.callbackURL(r))
	if err != nil {
		s.log.Warn("github sign-in: code exchange failed", "err", err)
		http.Redirect(w, r, "/login?error=github", http.StatusFound)
		return
	}
	gu, err := s.gh.User(ctx, tok)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	u, err := s.SignIn(ctx, gu)
	if errors.Is(err, ErrNotAllowed) {
		s.audit(ctx, s.store.Repos, nil, "", "auth.sign_in_refused", "github_user", gu.Login,
			map[string]any{"orgs": gu.Orgs})
		http.Redirect(w, r, "/login?error=not_allowed", http.StatusFound)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	secret := randomSecret("")
	if _, err := s.store.Sessions().Create(ctx, db.Session{Hash: hashSecret(secret), UserID: u.ID,
		ExpiresAt: s.now().Add(s.cfg.SessionTTL)}); err != nil {
		s.fail(w, r, err)
		return
	}
	http.SetCookie(w, s.cookie(SessionCookie, secret, int(s.cfg.SessionTTL.Seconds()), "/"))
	http.Redirect(w, r, redirect, http.StatusFound) //nolint:gosec // safeRedirect keeps it a relative path
}

// ErrNotAllowed means the sign-in rules refuse the account.
var ErrNotAllowed = errors.New("this account is not allowed to sign in")

// allowedToSignIn applies the rules: a platform admin always may; else the
// account must belong to an allowed GitHub organisation or have an
// invited email. With no rules set, only platform admins may sign in.
// OIDC sign-in has its own rules (allowedOIDC, oidc.go).
func allowedToSignIn(gu GitHubUser, rules db.SignInRules, info InstallInfo) bool {
	if info.IsPlatformAdmin(gu.Email, gu.Login) {
		return true
	}
	for _, o := range gu.Orgs {
		if slices.ContainsFunc(rules.GithubOrganizations, func(a string) bool { return strings.EqualFold(a, o) }) {
			return true
		}
	}
	return gu.Email != "" && slices.ContainsFunc(rules.InvitedEmails, func(e string) bool {
		return strings.EqualFold(e, gu.Email)
	})
}

// SignIn applies the sign-in rules to a GitHub account and returns its
// user, created or refreshed, and a member of the default team.
func (s *Server) SignIn(ctx context.Context, gu GitHubUser) (db.User, error) {
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		return db.User{}, err
	}
	st, err := s.store.Settings.Get(ctx)
	if err != nil {
		return db.User{}, err
	}
	if !allowedToSignIn(gu, st.SignIn, info) {
		return db.User{}, ErrNotAllowed
	}
	team, err := s.ensureDefaultTeam(ctx)
	if err != nil {
		return db.User{}, err
	}
	var out db.User
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		u, err := rp.Users.GetByGithubLogin(ctx, gu.Login)
		if errors.Is(err, db.ErrNotFound) && gu.Email != "" {
			u, err = rp.Users.GetByEmail(ctx, gu.Email)
		}
		name := gu.Name
		if name == "" {
			name = gu.Login
		}
		switch {
		case errors.Is(err, db.ErrNotFound):
			u, err = rp.Users.Create(ctx, db.User{Name: name, Email: optString(gu.Email),
				GithubLogin: optString(gu.Login), AvatarURL: optString(gu.AvatarURL)})
			if err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			u.Name, u.GithubLogin, u.AvatarURL = name, optString(gu.Login), optString(gu.AvatarURL)
			if gu.Email != "" {
				u.Email = optString(gu.Email)
			}
			if u, err = rp.Users.Update(ctx, u); err != nil {
				return err
			}
		}
		out = u
		return s.joinDefaultTeam(ctx, rp, u, team, "first sign-in")
	})
	return out, err
}

// joinDefaultTeam makes u, when a member of no team, a member of the
// default team: as Owner when the team has nobody yet, else as Developer.
func (s *Server) joinDefaultTeam(ctx context.Context, rp *db.Repos, u db.User, team db.Team, via string) error {
	ms, err := rp.Memberships.ListByUser(ctx, u.ID)
	if err != nil || len(ms) > 0 {
		return err
	}
	members, err := rp.Memberships.ListByTeam(ctx, team.ID)
	if err != nil {
		return err
	}
	tmpl := string(authz.TemplateDeveloper)
	if len(members) == 0 {
		tmpl = string(authz.TemplateOwner)
	}
	role, err := rp.Roles.GetByTemplate(ctx, team.ID, tmpl)
	if err != nil {
		return err
	}
	if _, err := rp.Memberships.Add(ctx, u.ID, team.ID, role.ID, nil); err != nil {
		return err
	}
	return s.auditTx(ctx, rp, &Caller{User: u}, team.ID, "member.joined", "user", u.ID,
		map[string]any{"role": role.Name, "via": via})
}

// ensureDefaultTeam returns the default team, creating it with the three
// default roles the first time.
func (s *Server) ensureDefaultTeam(ctx context.Context) (db.Team, error) {
	t, err := s.store.Teams.GetBySlug(ctx, DefaultTeamSlug)
	if err == nil || !errors.Is(err, db.ErrNotFound) {
		return t, err
	}
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		t, err = seedTeam(ctx, rp, DefaultTeamSlug, "Default")
		return err
	})
	if errors.Is(err, db.ErrConflict) {
		// Another replica made it first.
		return s.store.Teams.GetBySlug(ctx, DefaultTeamSlug)
	}
	return t, err
}

// Bootstrap is the dev-only PLOYD_DEV_BOOTSTRAP_TOKEN: it makes (once) a
// platform-admin user with GitHub login `login`, the default team with
// that user as Owner, and a personal API token of that user with secret
// `token`, limited to no team, so it acts as the user: Owner of the
// default team and platform admin (the kind e2e jobs create teams with
// it). A team API token would not do: it acts only in its own team with
// its role and never has platform-admin standing (WP-18b). A team token
// with the same secret, left by an earlier Bootstrap, is replaced.
// Running it again changes nothing.
func (s *Server) Bootstrap(ctx context.Context, token, login string) error {
	if token == "" {
		return errors.New("apiserver: empty bootstrap token")
	}
	team, err := s.ensureDefaultTeam(ctx)
	if err != nil {
		return err
	}
	return s.store.WithTx(ctx, func(rp *db.Repos) error {
		u, err := rp.Users.GetByGithubLogin(ctx, login)
		if errors.Is(err, db.ErrNotFound) {
			u, err = rp.Users.Create(ctx, db.User{Name: "Dev admin", GithubLogin: &login, IsInstallAdmin: true})
		}
		if err != nil {
			return err
		}
		owner, err := rp.Roles.GetByTemplate(ctx, team.ID, string(authz.TemplateOwner))
		if err != nil {
			return err
		}
		if _, err := rp.Memberships.Get(ctx, u.ID, team.ID); errors.Is(err, db.ErrNotFound) {
			if _, err := rp.Memberships.Add(ctx, u.ID, team.ID, owner.ID, nil); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		// The team token lookup comes first in tokenCaller, so an old
		// team token with this secret would shadow the personal one.
		if old, err := rp.Tokens.GetByHash(ctx, hashSecret(token)); err == nil {
			if err := rp.Tokens.Delete(ctx, old.ID); err != nil {
				return err
			}
		} else if !errors.Is(err, db.ErrNotFound) {
			return err
		}
		if _, err := rp.UserTokens().GetByHash(ctx, hashSecret(token)); err == nil {
			return nil
		} else if !errors.Is(err, db.ErrNotFound) {
			return err
		}
		prefix := token
		if len(prefix) > 8 {
			prefix = prefix[:8]
		}
		_, err = rp.UserTokens().Create(ctx, db.UserToken{UserID: u.ID, Name: "dev-bootstrap", Prefix: prefix,
			Hash: hashSecret(token)})
		return err
	})
}

// Logout implements POST /auth/logout.
func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie(SessionCookie); err == nil && ck.Value != "" {
		if err := s.store.Sessions().Delete(r.Context(), hashSecret(ck.Value)); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	http.SetCookie(w, s.cookie(SessionCookie, "", -1, "/"))
	w.WriteHeader(http.StatusNoContent)
}

// GetMe implements GET /me.
func (s *Server) GetMe(w http.ResponseWriter, r *http.Request) {
	c, _ := CallerFrom(r.Context())
	out := apiv1.Me{User: userToAPI(c.User), PlatformAdmin: c.PlatformAdmin}
	if c.User.ID == "" && c.Token != nil {
		out.User = apiv1.User{Id: c.Token.ID, Name: "token " + c.Token.Name}
	}
	ids := make([]string, 0, len(c.Memberships))
	for id := range c.Memberships {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return strings.Compare(c.Memberships[a].Team.Slug, c.Memberships[b].Team.Slug)
	})
	out.Memberships = make([]struct {
		Permissions *[]apiv1.PermissionName `json:"permissions,omitempty"`
		ProjectIds  *[]string               `json:"projectIds,omitempty"`
		RoleId      string                  `json:"roleId"`
		RoleName    *string                 `json:"roleName,omitempty"`
		Team        apiv1.Team              `json:"team"`
	}, len(ids))
	for i, id := range ids {
		m := c.Memberships[id]
		e := &out.Memberships[i]
		e.Team, e.RoleId, e.RoleName = teamToAPI(m.Team), m.Role.ID, new(m.Role.Name)
		e.ProjectIds = new(nonNil(m.ProjectIDs))
		e.Permissions = new(permNames(m.Role.Permissions))
	}
	writeJSON(w, http.StatusOK, out)
}
