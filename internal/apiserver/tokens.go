// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

// Personal API tokens (WP-18b, openapi /tokens). A token acts as the user
// who made it, with that user's current role in each team (caller.go reads
// them on every request), limited to the teams it names. The secret is
// shown once; only its SHA-256 is kept.

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

// TokenSecretPrefix starts every API token secret.
const TokenSecretPrefix = "pld_"

func userTokenToAPI(t db.UserToken) apiv1.ApiToken {
	out := apiv1.ApiToken{Id: t.ID, Name: t.Name, Prefix: new(t.Prefix), CreatedAt: t.CreatedAt.UTC(),
		Teams: new(nonNil(t.TeamIDs))}
	if t.ExpiresAt != nil {
		out.ExpiresAt = new(t.ExpiresAt.UTC())
	}
	if t.LastUsedAt != nil {
		out.LastUsedAt = new(t.LastUsedAt.UTC())
	}
	return out
}

// tokenOwner is the signed-in user managing their tokens. Tokens are made
// and revoked from a session only, so a token limited to one team cannot
// mint a wider one.
func tokenOwner(c *Caller, write bool) (string, error) {
	if c.User.ID == "" || c.Token != nil {
		return "", errForbidden("personal API tokens belong to signed-in users")
	}
	if write && c.Personal != nil {
		return "", errForbidden("sign in to the dashboard to create or revoke API tokens")
	}
	return c.User.ID, nil
}

// ListTokens implements GET /tokens.
func (s *Server) ListTokens(w http.ResponseWriter, r *http.Request) {
	c, _ := CallerFrom(r.Context())
	uid, err := tokenOwner(c, false)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ts, err := s.store.UserTokens().ListByUser(r.Context(), uid)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.ApiToken, len(ts))
	for i, t := range ts {
		out[i] = userTokenToAPI(t)
	}
	writeJSON(w, http.StatusOK, struct {
		Items []apiv1.ApiToken `json:"items"`
	}{out})
}

// CreateToken implements POST /tokens.
func (s *Server) CreateToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	uid, err := tokenOwner(c, true)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var in apiv1.CreateTokenJSONBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		s.fail(w, r, errBadRequest("name must be 1 to 100 characters"))
		return
	}
	var teams []string
	if in.Teams != nil {
		teams = slices.Compact(slices.Sorted(slices.Values(*in.Teams)))
		for _, id := range teams {
			if _, member := c.Memberships[id]; !member {
				s.fail(w, r, errBadRequest("teams: you are not a member of "+id))
				return
			}
		}
	}
	t := db.UserToken{UserID: uid, Name: in.Name, TeamIDs: teams}
	if in.ExpiresInDays != nil {
		if *in.ExpiresInDays < 1 || *in.ExpiresInDays > 365 {
			s.fail(w, r, errBadRequest("expiresInDays must be 1 to 365"))
			return
		}
		t.ExpiresAt = new(s.now().Add(time.Duration(*in.ExpiresInDays) * 24 * time.Hour))
	}
	secret := randomSecret(TokenSecretPrefix)
	t.Prefix, t.Hash = secret[:len(TokenSecretPrefix)+4], hashSecret(secret)
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if t, err = rp.UserTokens().Create(ctx, t); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, "", "token.create", "token", t.ID, map[string]any{"name": t.Name,
			"teams": nonNil(t.TeamIDs)})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		apiv1.ApiToken
		Secret string `json:"secret"`
	}{userTokenToAPI(t), secret})
}

// DeleteToken implements DELETE /tokens/{token}: revoke one of the
// caller's tokens.
func (s *Server) DeleteToken(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	uid, err := tokenOwner(c, true)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.UserTokens().Delete(ctx, uid, id); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, "", "token.delete", "token", id, nil)
	})
	if errors.Is(err, db.ErrNotFound) {
		err = errNotFound("no such token")
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
