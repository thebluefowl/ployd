// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package oidc_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"testing"

	fakeoidc "github.com/thebluefowl/ployd/internal/fakes/oidc"
	"github.com/thebluefowl/ployd/internal/oidc"
)

func TestParseMappingAndMatch(t *testing.T) {
	m, err := oidc.ParseMapping(`[{"group":"a","team":"x","role":"owner"},{"group":"b","team":"y"}]`)
	if err != nil || len(m) != 2 {
		t.Fatalf("%+v %v", m, err)
	}
	if got := oidc.Match(m, []string{"b", "c"}); len(got) != 1 || got[0].Team != "y" {
		t.Fatalf("match: %+v", got)
	}
	for _, bad := range []string{`{}`, `[{"group":"a"}]`, `[{"team":"x"}]`} {
		if _, err := oidc.ParseMapping(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if m, err := oidc.ParseMapping(" "); err != nil || m != nil {
		t.Fatalf("empty: %+v %v", m, err)
	}
}

// code runs the authorization step against the fake and returns the code.
func code(t *testing.T, p *oidc.Provider, nonce, verifier string) string {
	t.Helper()
	u, err := p.AuthCodeURL(context.Background(), "st", nonce, verifier, "http://app.test/cb")
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc.Query().Get("state") != "st" {
		t.Fatalf("redirect %v", loc)
	}
	return loc.Query().Get("code")
}

func TestExchange(t *testing.T) {
	idp := fakeoidc.New(fakeoidc.Options{ClientID: "c", ClientSecret: "s", GroupsClaim: "roles"})
	defer idp.Close()
	idp.AddUser(fakeoidc.User{Subject: "u1", Email: "u1@x.test", EmailVerified: true, Name: "U", Groups: []string{"g1", "g2"}})
	idp.SignIn("u1")
	p, err := oidc.New(oidc.Config{Issuer: idp.URL, ClientID: "c", ClientSecret: "s", GroupsClaim: "roles"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := p.Exchange(ctx, code(t, p, "n1", "verifier-0123456789-0123456789-0123456789"), "verifier-0123456789-0123456789-0123456789", "n1", "http://app.test/cb")
	if err != nil {
		t.Fatal(err)
	}
	if id.Subject != "u1" || id.Issuer != idp.URL || !id.EmailVerified || !slices.Equal(id.Groups, []string{"g1", "g2"}) {
		t.Fatalf("identity: %+v", id)
	}
	// A nonce that is not the one sent is refused.
	if _, err := p.Exchange(ctx, code(t, p, "n2", "verifier-0123456789-0123456789-0123456789"), "verifier-0123456789-0123456789-0123456789", "other", "http://app.test/cb"); !errors.Is(err, oidc.ErrInvalidToken) {
		t.Fatalf("wrong nonce: %v", err)
	}
	// A wrong PKCE verifier fails the exchange.
	if _, err := p.Exchange(ctx, code(t, p, "n3", "verifier-0123456789-0123456789-0123456789"), "another-verifier-0123456789-0123456789-01", "n3", "http://app.test/cb"); err == nil {
		t.Fatal("wrong verifier accepted")
	}
	if idp.Exchanges() != 2 {
		t.Fatalf("%d exchanges", idp.Exchanges())
	}
	if _, err := oidc.New(oidc.Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
}
