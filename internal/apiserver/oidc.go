// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

// OIDC sign-in beside GitHub OAuth (WP-18a). The provider is configured
// from chart values (signIn.oidc → PLOYD_OIDC_*); internal/oidc runs the
// code flow and verifies the ID token. Here: the sign-in rules (an OIDC
// group in signIn.oidcGroups, an invited verified email, or a platform
// admin), the user record (identified by issuer and subject), and the
// group-to-team mapping.

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/oidc"
)

// oidcStateCookie holds state, nonce, PKCE verifier and where to return,
// for ten minutes.
const oidcStateCookie = "ployd_oidc_state"

func (s *Server) oidcCallbackURL(r *http.Request) string {
	return strings.TrimSuffix(s.callbackURL(r), "/auth/github/callback") + "/auth/oidc/callback"
}

// GetAuthProviders implements GET /auth/providers.
func (s *Server) GetAuthProviders(w http.ResponseWriter, _ *http.Request) {
	type oidcOut struct {
		DisplayName string `json:"displayName"`
	}
	out := struct {
		Github bool     `json:"github"`
		OIDC   *oidcOut `json:"oidc,omitempty"`
	}{Github: true}
	if s.cfg.OIDC != nil {
		out.OIDC = &oidcOut{DisplayName: s.cfg.OIDC.DisplayName()}
	}
	writeJSON(w, http.StatusOK, out)
}

// OidcLogin implements GET /auth/oidc/login: redirect to the provider.
func (s *Server) OidcLogin(w http.ResponseWriter, r *http.Request, params apiv1.OidcLoginParams) {
	if s.cfg.OIDC == nil {
		writeError(w, http.StatusNotFound, "not_found", "OIDC sign-in is not configured")
		return
	}
	state, nonce, verifier := randomSecret(""), randomSecret(""), randomSecret("")
	back := base64.RawURLEncoding.EncodeToString([]byte(safeRedirect(deref(params.RedirectTo))))
	u, err := s.cfg.OIDC.AuthCodeURL(r.Context(), state, nonce, verifier, s.oidcCallbackURL(r))
	if err != nil {
		s.log.Warn("oidc sign-in: provider unavailable", "err", err)
		http.Redirect(w, r, "/login?error=oidc", http.StatusFound)
		return
	}
	http.SetCookie(w, s.cookie(oidcStateCookie, strings.Join([]string{state, nonce, verifier, back}, "."), 600,
		BasePath+"/auth"))
	http.Redirect(w, r, u, http.StatusFound) //nolint:gosec // the configured provider's authorization endpoint
}

// OidcCallback implements GET /auth/oidc/callback.
func (s *Server) OidcCallback(w http.ResponseWriter, r *http.Request, params apiv1.OidcCallbackParams) {
	ck, err := r.Cookie(oidcStateCookie)
	http.SetCookie(w, s.cookie(oidcStateCookie, "", -1, BasePath+"/auth"))
	if s.cfg.OIDC == nil {
		writeError(w, http.StatusNotFound, "not_found", "OIDC sign-in is not configured")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "sign-in expired: start again")
		return
	}
	parts := strings.Split(ck.Value, ".")
	if len(parts) != 4 || parts[0] == "" || subtle.ConstantTimeCompare([]byte(parts[0]), []byte(params.State)) != 1 {
		writeError(w, http.StatusBadRequest, "bad_request", "sign-in state does not match: start again")
		return
	}
	nonce, verifier := parts[1], parts[2]
	redirect := "/"
	if b, err := base64.RawURLEncoding.DecodeString(parts[3]); err == nil {
		redirect = safeRedirect(string(b))
	}
	if params.Error != nil || params.Code == nil || *params.Code == "" {
		http.Redirect(w, r, "/login?error=oidc", http.StatusFound)
		return
	}
	ctx := r.Context()
	id, err := s.cfg.OIDC.Exchange(ctx, *params.Code, verifier, nonce, s.oidcCallbackURL(r))
	if err != nil {
		s.log.Warn("oidc sign-in failed", "err", err)
		http.Redirect(w, r, "/login?error=oidc", http.StatusFound)
		return
	}
	u, err := s.SignInOIDC(ctx, id)
	if errors.Is(err, ErrNotAllowed) {
		s.audit(ctx, s.store.Repos, nil, "", "auth.sign_in_refused", "oidc_subject", id.Subject,
			map[string]any{"issuer": id.Issuer, "groups": nonNil(id.Groups)})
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

// verifiedEmail is the identity's email when the provider vouches for it;
// an unverified email is never stored or trusted (it could name a platform
// admin).
func verifiedEmail(id oidc.Identity) string {
	if id.EmailVerified {
		return id.Email
	}
	return ""
}

// allowedOIDC applies the sign-in rules to an OIDC identity.
func allowedOIDC(id oidc.Identity, rules db.SignInRules, info InstallInfo) bool {
	email := verifiedEmail(id)
	if email != "" && info.IsPlatformAdmin(email, "") {
		return true
	}
	for _, g := range id.Groups {
		if slices.Contains(rules.OIDCGroups, g) {
			return true
		}
	}
	return email != "" && slices.ContainsFunc(rules.InvitedEmails, func(e string) bool {
		return strings.EqualFold(e, email)
	})
}

// teamMapping is the group-to-team mapping: the install settings' (set by
// a platform admin in the app: install_settings.oidc.teamMapping) when it
// has one, else the chart's.
func (s *Server) teamMapping(st db.InstallSettings) []oidc.GroupMapping {
	if raw, ok := st.OIDC["teamMapping"]; ok {
		if b, err := json.Marshal(raw); err == nil {
			if m, err := oidc.ParseMapping(string(b)); err == nil && len(m) > 0 {
				return m
			}
		}
	}
	return s.cfg.OIDC.TeamMapping()
}

// SignInOIDC applies the sign-in rules to a verified OIDC identity and
// returns its user, created or refreshed, with the memberships its groups
// map to; with none, it joins the default team as a GitHub sign-in does.
func (s *Server) SignInOIDC(ctx context.Context, id oidc.Identity) (db.User, error) {
	if s.cfg.OIDC == nil {
		return db.User{}, errors.New("apiserver: OIDC is not configured")
	}
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		return db.User{}, err
	}
	st, err := s.store.Settings.Get(ctx)
	if err != nil {
		return db.User{}, err
	}
	if !allowedOIDC(id, st.SignIn, info) {
		return db.User{}, ErrNotAllowed
	}
	team, err := s.ensureDefaultTeam(ctx)
	if err != nil {
		return db.User{}, err
	}
	mapping := oidc.Match(s.teamMapping(st), id.Groups)
	email := verifiedEmail(id)
	name := id.Name
	if name == "" {
		name = firstNonEmpty(email, id.Subject)
	}
	var out db.User
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		u, err := rp.Users.GetByOIDC(ctx, id.Issuer, id.Subject)
		if errors.Is(err, db.ErrNotFound) && email != "" {
			u, err = rp.Users.GetByEmail(ctx, email)
			if err == nil && u.OIDCSubject != nil {
				// That email belongs to another OIDC account.
				return ErrNotAllowed
			}
		}
		switch {
		case errors.Is(err, db.ErrNotFound):
			u, err = rp.Users.Create(ctx, db.User{Name: name, Email: optString(email),
				OIDCIssuer: &id.Issuer, OIDCSubject: &id.Subject})
		case err != nil:
			return err
		default:
			u.Name, u.OIDCIssuer, u.OIDCSubject = name, &id.Issuer, &id.Subject
			if email != "" {
				u.Email = &email
			}
			u, err = rp.Users.Update(ctx, u)
		}
		if err != nil {
			return err
		}
		out = u
		for _, m := range mapping {
			if err := s.joinMapped(ctx, rp, u, m); err != nil {
				return err
			}
		}
		return s.joinDefaultTeam(ctx, rp, u, team, "first sign-in (oidc)")
	})
	return out, err
}

// joinMapped adds u to the mapping's team with its role, unless u is a
// member already (a role set in the app wins over the mapping). A team or
// role that does not exist is skipped and logged.
func (s *Server) joinMapped(ctx context.Context, rp *db.Repos, u db.User, m oidc.GroupMapping) error {
	team, err := rp.Teams.GetBySlug(ctx, m.Team)
	if errors.Is(err, db.ErrNotFound) {
		s.log.Warn("oidc team mapping: no such team", "team", m.Team, "group", m.Group)
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := rp.Memberships.Get(ctx, u.ID, team.ID); err == nil {
		return nil
	} else if !errors.Is(err, db.ErrNotFound) {
		return err
	}
	want := m.Role
	if want == "" {
		want = string(authz.TemplateDeveloper)
	}
	roles, err := rp.Roles.ListByTeam(ctx, team.ID)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(roles, func(r db.Role) bool {
		return (r.Template != db.TemplateCustom && strings.EqualFold(r.Template, want)) || strings.EqualFold(r.Name, want)
	})
	if i < 0 {
		s.log.Warn("oidc team mapping: no such role", "team", m.Team, "role", want)
		return nil
	}
	if _, err := rp.Memberships.Add(ctx, u.ID, team.ID, roles[i].ID, nil); err != nil {
		return err
	}
	return s.auditTx(ctx, rp, &Caller{User: u}, team.ID, "member.joined", "user", u.ID,
		map[string]any{"role": roles[i].Name, "via": "oidc group " + m.Group})
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
