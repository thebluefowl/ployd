// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package oidc is Ployd's sign-in with a generic OpenID Connect provider
// (Okta, Google Workspace, Entra ID, Keycloak; WP-18a), beside GitHub
// OAuth. It runs the authorization code flow with PKCE and a nonce,
// verifies the ID token against the issuer's keys (coreos/go-oidc) and
// returns who signed in and their groups. What the groups allow (sign-in
// rules, group-to-team mapping) is decided by the API (internal/apiserver).
package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Config configures one OIDC provider (chart values signIn.oidc).
type Config struct {
	// Issuer is the provider's issuer URL; discovery is at
	// Issuer/.well-known/openid-configuration.
	Issuer       string
	ClientID     string
	ClientSecret string
	// Scopes are requested besides "openid" (default: email, profile,
	// groups).
	Scopes []string
	// GroupsClaim names the claim holding the user's groups (default
	// "groups"); a string or a list of strings.
	GroupsClaim string
	// DisplayName labels the sign-in button (default "SSO").
	DisplayName string
	// TeamMapping maps provider groups to Ployd teams.
	TeamMapping []GroupMapping
	// HTTPClient talks to the provider (default http.DefaultClient).
	HTTPClient *http.Client
}

// GroupMapping makes a member of Group a member of Team (a team slug) with
// Role (a role name or default template name of that team; default
// "developer") on sign-in.
type GroupMapping struct {
	Group string `json:"group"`
	Team  string `json:"team"`
	Role  string `json:"role,omitempty"`
}

// ParseMapping reads a JSON list of GroupMapping (chart values
// signIn.oidc.teamMapping).
func ParseMapping(s string) ([]GroupMapping, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var m []GroupMapping
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("oidc: team mapping: %w", err)
	}
	for i, g := range m {
		if g.Group == "" || g.Team == "" {
			return nil, fmt.Errorf("oidc: team mapping %d: group and team are required", i)
		}
	}
	return m, nil
}

// Match returns the mappings whose group is in groups, in mapping order.
func Match(mapping []GroupMapping, groups []string) []GroupMapping {
	var out []GroupMapping
	for _, m := range mapping {
		if slices.Contains(groups, m.Group) {
			out = append(out, m)
		}
	}
	return out
}

// Identity is a verified OIDC account.
type Identity struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Groups        []string
}

// Provider signs people in with one OIDC provider. Discovery happens on
// first use and is retried until it succeeds, so ployd-api starts while
// the provider is unreachable.
type Provider struct {
	cfg Config

	mu sync.Mutex
	p  *gooidc.Provider
}

// New checks cfg and returns a provider.
func New(cfg Config) (*Provider, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" {
		return nil, errors.New("oidc: issuer and client ID are required")
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if cfg.DisplayName == "" {
		cfg.DisplayName = "SSO"
	}
	if cfg.Scopes == nil {
		cfg.Scopes = []string{"email", "profile", "groups"}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	return &Provider{cfg: cfg}, nil
}

// DisplayName labels the sign-in button.
func (p *Provider) DisplayName() string { return p.cfg.DisplayName }

// TeamMapping is the configured group-to-team mapping.
func (p *Provider) TeamMapping() []GroupMapping { return slices.Clone(p.cfg.TeamMapping) }

func (p *Provider) ctx(ctx context.Context) context.Context {
	return gooidc.ClientContext(ctx, p.cfg.HTTPClient)
}

func (p *Provider) provider(ctx context.Context) (*gooidc.Provider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.p != nil {
		return p.p, nil
	}
	gp, err := gooidc.NewProvider(p.ctx(ctx), p.cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc: discovery: %w", err)
	}
	p.p = gp
	return gp, nil
}

func (p *Provider) oauth(gp *gooidc.Provider, redirectURL string) *oauth2.Config {
	scopes := append([]string{gooidc.ScopeOpenID}, p.cfg.Scopes...)
	return &oauth2.Config{ClientID: p.cfg.ClientID, ClientSecret: p.cfg.ClientSecret, Endpoint: gp.Endpoint(),
		RedirectURL: redirectURL, Scopes: scopes}
}

// AuthCodeURL is where to send the browser: the provider's authorization
// endpoint with state, nonce and the PKCE challenge of verifier.
func (p *Provider) AuthCodeURL(ctx context.Context, state, nonce, verifier, redirectURL string) (string, error) {
	gp, err := p.provider(ctx)
	if err != nil {
		return "", err
	}
	return p.oauth(gp, redirectURL).AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), gooidc.Nonce(nonce)), nil
}

// ErrInvalidToken means the provider's answer did not verify (signature,
// issuer, audience, expiry or nonce).
var ErrInvalidToken = errors.New("oidc: invalid ID token")

// Exchange redeems code (with the PKCE verifier), verifies the ID token
// and its nonce, and returns the identity it names.
func (p *Provider) Exchange(ctx context.Context, code, verifier, nonce, redirectURL string) (Identity, error) {
	gp, err := p.provider(ctx)
	if err != nil {
		return Identity{}, err
	}
	ctx = p.ctx(ctx)
	tok, err := p.oauth(gp, redirectURL).Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return Identity{}, fmt.Errorf("oidc: code exchange: %w", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Identity{}, fmt.Errorf("%w: no id_token in the token response", ErrInvalidToken)
	}
	idt, err := gp.Verifier(&gooidc.Config{ClientID: p.cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if nonce == "" || idt.Nonce != nonce {
		return Identity{}, fmt.Errorf("%w: nonce does not match", ErrInvalidToken)
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	id := Identity{Issuer: idt.Issuer, Subject: idt.Subject}
	fill(&id, claims, p.cfg.GroupsClaim)
	if _, has := claims[p.cfg.GroupsClaim]; !has || id.Email == "" {
		// Some providers put groups or email only in userinfo.
		if ui, err := gp.UserInfo(ctx, oauth2.StaticTokenSource(tok)); err == nil && ui.Subject == idt.Subject {
			var more map[string]any
			if ui.Claims(&more) == nil {
				extra := Identity{}
				fill(&extra, more, p.cfg.GroupsClaim)
				if id.Email == "" {
					id.Email, id.EmailVerified = extra.Email, extra.EmailVerified
				}
				if id.Name == "" {
					id.Name = extra.Name
				}
				if _, has := claims[p.cfg.GroupsClaim]; !has {
					id.Groups = extra.Groups
				}
			}
		}
	}
	return id, nil
}

func fill(id *Identity, claims map[string]any, groupsClaim string) {
	if s, ok := claims["email"].(string); ok {
		id.Email = s
	}
	switch v := claims["email_verified"].(type) {
	case bool:
		id.EmailVerified = v
	case string:
		id.EmailVerified = v == "true"
	}
	for _, k := range []string{"name", "preferred_username"} {
		if s, ok := claims[k].(string); ok && s != "" && id.Name == "" {
			id.Name = s
		}
	}
	switch v := claims[groupsClaim].(type) {
	case string:
		id.Groups = []string{v}
	case []any:
		for _, g := range v {
			if s, ok := g.(string); ok {
				id.Groups = append(id.Groups, s)
			}
		}
	}
}
