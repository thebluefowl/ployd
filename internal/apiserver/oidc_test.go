// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	fakeoidc "github.com/thebluefowl/ployd/internal/fakes/oidc"
	"github.com/thebluefowl/ployd/internal/oidc"
)

func newOIDCEnv(t *testing.T, mapping []oidc.GroupMapping) (*env, *fakeoidc.Server) {
	t.Helper()
	idp := fakeoidc.New(fakeoidc.Options{ClientID: "ployd", ClientSecret: "s3cret"})
	t.Cleanup(idp.Close)
	p, err := oidc.New(oidc.Config{Issuer: idp.URL, ClientID: "ployd", ClientSecret: "s3cret", DisplayName: "Okta",
		TeamMapping: mapping})
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvWith(t, func(c *apiserver.Config) { c.OIDC = p })
	return e, idp
}

// oidcBrowser follows the redirects through the provider and stops when
// sent back to the dashboard.
func (e *env) oidcBrowser(idp *fakeoidc.Server) *client {
	jar, _ := cookiejar.New(nil)
	return &client{e: e, http: &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if strings.HasPrefix(req.URL.Path, "/api/v1/") || strings.HasPrefix(req.URL.String(), idp.URL) {
			return nil
		}
		return http.ErrUseLastResponse
	}}}
}

// oidcSignIn runs the OIDC flow as subject and returns where the browser
// was sent at the end.
func (c *client) oidcSignIn(idp *fakeoidc.Server, subject, redirectTo string) string {
	c.e.t.Helper()
	idp.SignIn(subject)
	resp, err := c.http.Get(c.e.srv.URL + "/api/v1/auth/oidc/login?redirect_to=" + url.QueryEscape(redirectTo))
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		b, _ := io.ReadAll(resp.Body)
		c.e.t.Fatalf("oidc sign-in ended with %d: %s", resp.StatusCode, b)
	}
	return resp.Header.Get("Location")
}

func (e *env) allowOIDC(groups []string, invited ...string) {
	e.t.Helper()
	st, err := e.store.Settings.Get(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	st.SignIn.OIDCGroups, st.SignIn.InvitedEmails = groups, invited
	if _, err := e.store.Settings.Put(e.ctx, st); err != nil {
		e.t.Fatal(err)
	}
}

// Acceptance (WP-18a): OIDC sign-in beside GitHub; an account outside the
// allowed OIDC groups (and not invited) is refused; group-to-team mapping
// from the groups claim.
func TestOIDCSignIn(t *testing.T) {
	e, idp := newOIDCEnv(t, []oidc.GroupMapping{{Group: "mobile-devs", Team: "mobile", Role: "owner"},
		{Group: "mobile-devs", Team: "missing"}})
	e.allowOIDC([]string{"engineering"}, "guest@partner.test")
	var team apiv1.Team
	if code, b := e.rootToken().do("POST", "/teams", apiv1.TeamCreate{Slug: "mobile", Name: "Mobile"}, &team); code != http.StatusCreated {
		t.Fatalf("create team: %d %s", code, b)
	}
	var prov struct {
		Github bool `json:"github"`
		OIDC   *struct {
			DisplayName string `json:"displayName"`
		} `json:"oidc"`
	}
	if code, _ := e.browser().do("GET", "/auth/providers", nil, &prov); code != http.StatusOK || !prov.Github ||
		prov.OIDC == nil || prov.OIDC.DisplayName != "Okta" {
		t.Fatalf("providers: %+v", prov)
	}

	idp.AddUser(fakeoidc.User{Subject: "u-ada", Email: "ada@acme.test", EmailVerified: true, Name: "Ada",
		Groups: []string{"engineering", "mobile-devs"}})
	ada := e.oidcBrowser(idp)
	if loc := ada.oidcSignIn(idp, "u-ada", "/projects"); loc != "/projects" {
		t.Fatalf("ada redirected to %q", loc)
	}
	var me apiv1.Me
	if code, b := ada.do("GET", "/me", nil, &me); code != http.StatusOK {
		t.Fatalf("/me: %d %s", code, b)
	}
	if me.User.Name != "Ada" || len(me.Memberships) != 1 || me.Memberships[0].Team.Id != team.Id ||
		*me.Memberships[0].RoleName != "Owner" {
		t.Fatalf("ada: %+v", me)
	}
	// Signing in again is the same user.
	ada2 := e.oidcBrowser(idp)
	ada2.oidcSignIn(idp, "u-ada", "/")
	if n := e.count(`SELECT count(*) FROM users WHERE oidc_subject = 'u-ada'`); n != 1 {
		t.Fatalf("%d users for one subject", n)
	}

	// Outside the allowed groups: refused, and audited.
	idp.AddUser(fakeoidc.User{Subject: "u-eve", Email: "eve@acme.test", EmailVerified: true, Groups: []string{"sales"}})
	eve := e.oidcBrowser(idp)
	if loc := eve.oidcSignIn(idp, "u-eve", "/"); loc != "/login?error=not_allowed" {
		t.Fatalf("eve redirected to %q", loc)
	}
	if code, _ := eve.do("GET", "/me", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("refused account has a session: %d", code)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'auth.sign_in_refused' AND target_id = 'u-eve'`); n != 1 {
		t.Fatal("refusal not audited")
	}
	// An invited email counts only when the provider verified it.
	idp.AddUser(fakeoidc.User{Subject: "u-mal", Email: "guest@partner.test", EmailVerified: false})
	if loc := e.oidcBrowser(idp).oidcSignIn(idp, "u-mal", "/"); loc != "/login?error=not_allowed" {
		t.Fatalf("unverified invited email: %q", loc)
	}
	idp.AddUser(fakeoidc.User{Subject: "u-gus", Email: "guest@partner.test", EmailVerified: true, Name: "Gus"})
	gus := e.oidcBrowser(idp)
	if loc := gus.oidcSignIn(idp, "u-gus", "/"); loc != "/" {
		t.Fatalf("invited guest: %q", loc)
	}
	// No mapped group: the default team, as a GitHub sign-in.
	gus.do("GET", "/me", nil, &me)
	if len(me.Memberships) != 1 || me.Memberships[0].Team.Slug != apiserver.DefaultTeamSlug {
		t.Fatalf("gus: %+v", me.Memberships)
	}

	// A token whose signature does not verify is refused.
	idp.SignWithWrongKey(true)
	if loc := e.oidcBrowser(idp).oidcSignIn(idp, "u-ada", "/"); loc != "/login?error=oidc" {
		t.Fatalf("bad signature: %q", loc)
	}
	idp.SignWithWrongKey(false)

	// A callback whose state is not the browser's is refused.
	c := e.oidcBrowser(idp)
	idp.SignIn("u-ada")
	resp, err := c.http.Get(e.srv.URL + "/api/v1/auth/oidc/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if code, b := c.do("GET", "/auth/oidc/callback?code=x&state=forged", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("forged state: %d %s", code, b)
	}
}

// Without OIDC configured the sign-in page offers GitHub only and the OIDC
// endpoints answer 404.
func TestOIDCOff(t *testing.T) {
	e := newEnv(t)
	var prov map[string]any
	e.browser().do("GET", "/auth/providers", nil, &prov)
	if _, ok := prov["oidc"]; ok || prov["github"] != true {
		t.Fatalf("providers: %v", prov)
	}
	if code, b := e.browser().do("GET", "/auth/oidc/login", nil, nil); code != http.StatusNotFound {
		t.Fatalf("oidc login when off: %d %s", code, b)
	}
}
