// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gh "github.com/google/go-github/v93/github"

	fake "github.com/thebluefowl/ployd/internal/fakes/github"
	"github.com/thebluefowl/ployd/test/fixtures"
)

const secret = "whsec"

// receiver checks signatures with go-github's validator, as ployd-api will.
type receiver struct {
	mu     sync.Mutex
	pushes []*gh.PushEvent
	srv    *httptest.Server
}

func newReceiver(t *testing.T) *receiver {
	rc := &receiver{}
	rc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := gh.ValidatePayload(r, []byte(secret))
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		ev, err := gh.ParseWebHook(gh.WebHookType(r), payload)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if p, ok := ev.(*gh.PushEvent); ok {
			rc.mu.Lock()
			rc.pushes = append(rc.pushes, p)
			rc.mu.Unlock()
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(rc.srv.Close)
	return rc
}

func (rc *receiver) last() *gh.PushEvent {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.pushes) == 0 {
		return nil
	}
	return rc.pushes[len(rc.pushes)-1]
}

func keyPEM(t *testing.T) (*rsa.PrivateKey, []byte) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}

func startFromEnv(t *testing.T, env map[string]string) *fake.Server {
	t.Helper()
	c, err := configFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f, err := start(c, ln)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	return f
}

func ghClient(t *testing.T, base, tok string) *gh.Client {
	base += "/"
	c, err := gh.NewClient(gh.WithAuthToken(tok), gh.WithURLs(&base, &base))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func untar(t *testing.T, r io.Reader) (string, map[string][]byte) {
	t.Helper()
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	top, files := "", map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return top, files
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		dir, rest, _ := strings.Cut(h.Name, "/")
		top = dir
		files[rest], _ = io.ReadAll(tr)
	}
}

// The full kind flow, in process: the API's view (an App JWT signed with
// the shared key, an installation token, the tarball for the pushed SHA)
// and the test's view (/__fake/state, /__fake/push).
func TestServesFixtureAndPushes(t *testing.T) {
	key, pemBytes := keyPEM(t)
	rc := newReceiver(t)
	f := startFromEnv(t, map[string]string{
		"PLOYD_FAKE_WEBHOOK_URL":     rc.srv.URL,
		"PLOYD_FAKE_WEBHOOK_SECRET":  secret,
		"PLOYD_FAKE_APP_ID":          "4242",
		"PLOYD_FAKE_APP_PRIVATE_KEY": string(pemBytes),
	})
	ctx := context.Background()

	if resp, err := http.Get(f.URL + "/healthz"); err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	st := f.State()
	// Every fixture is a repository (vite-spa, express-app since WP-13, and
	// the benchmark fixtures).
	var vite *fake.ControlRepo
	for i := range st.Repos {
		if st.Repos[i].FullName == "acme/vite-spa" {
			vite = &st.Repos[i]
		}
	}
	if st.AppID != 4242 || len(st.Repos) != len(fixtures.Repos()) || vite == nil || vite.InstallationID == 0 {
		t.Fatalf("state %+v", st)
	}
	head := vite.Heads["main"]

	// POST /__fake/push sends a signed push for the fixture's head.
	resp, err := http.Post(f.URL+"/__fake/push", "application/json", strings.NewReader(`{"repo":"acme/vite-spa","branch":"main"}`))
	if err != nil {
		t.Fatal(err)
	}
	var res fake.ControlPushResult
	_ = json.NewDecoder(resp.Body).Decode(&res)
	resp.Body.Close()
	if resp.StatusCode != 200 || res.SHA != head || res.StatusCode != 202 {
		t.Fatalf("push: %d %+v", resp.StatusCode, res)
	}
	ev := rc.last()
	if ev == nil || ev.GetAfter() != head || ev.GetRepo().GetFullName() != "acme/vite-spa" || ev.GetInstallation().GetID() != vite.InstallationID {
		t.Fatalf("push event %+v", ev)
	}

	// The API side: JWT with the shared key -> installation token ->
	// tarball of the pushed SHA, with GitHub's layout.
	jwt, err := fake.SignAppJWT(key, 4242, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := ghClient(t, f.URL, jwt).Apps.CreateInstallationToken(ctx, ev.GetInstallation().GetID(), nil)
	if err != nil {
		t.Fatalf("installation token: %v", err)
	}
	ic := ghClient(t, f.URL, tok.GetToken())
	if p, _, err := ic.Repositories.GetPermissionLevel(ctx, "acme", "vite-spa", "e2e-admin"); err != nil || p.GetPermission() != "admin" {
		t.Errorf("e2e-admin permission: %v %v", p.GetPermission(), err)
	}
	req, _ := http.NewRequest(http.MethodGet, f.URL+"/repos/acme/vite-spa/tarball/"+head, nil)
	req.Header.Set("Authorization", "Bearer "+tok.GetToken())
	resp, err = http.DefaultClient.Do(req) // follows the redirect, like curl -L
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("tarball: %v %v", resp, err)
	}
	top, files := untar(t, resp.Body)
	resp.Body.Close()
	if top != "acme-vite-spa-"+head[:7] {
		t.Errorf("top-level dir %q", top)
	}
	want, _ := fs.ReadFile(fixtures.ViteSPA(), "index.html")
	if !bytes.Equal(files["index.html"], want) || files["package-lock.json"] == nil || files["src/main.js"] == nil {
		t.Errorf("tarball files: %v", keys(files))
	}

	// A change pushed through the control endpoint gets a new SHA whose
	// tarball has the new content.
	body := `{"repo":"acme/vite-spa","branch":"main","message":"v2","files":{"src/message.js":"export const message = \"v2\";\n"}}`
	resp, err = http.Post(f.URL+"/__fake/push", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&res)
	resp.Body.Close()
	if res.SHA == head || res.Before != head || rc.last().GetAfter() != res.SHA {
		t.Fatalf("second push %+v", res)
	}
	req, _ = http.NewRequest(http.MethodGet, f.URL+"/repos/acme/vite-spa/tarball/"+res.SHA, nil)
	req.Header.Set("Authorization", "token "+tok.GetToken())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, files = untar(t, resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(files["src/message.js"]), `"v2"`) || files["index.html"] == nil {
		t.Errorf("second tarball message.js %q", files["src/message.js"])
	}
}

// The configured user signs in through OAuth and belongs to the allowed
// organisation.
func TestOAuthUser(t *testing.T) {
	f := startFromEnv(t, map[string]string{
		"PLOYD_FAKE_OAUTH_CLIENT_ID":     "cid",
		"PLOYD_FAKE_OAUTH_CLIENT_SECRET": "csec",
		"PLOYD_FAKE_USER":                "octo",
		"PLOYD_FAKE_USER_ORGS":           "acme, other",
	})
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(f.URL + "/login/oauth/authorize?client_id=cid&state=s&redirect_uri=http://x.test/cb")
	if err != nil || resp.StatusCode != 302 {
		t.Fatalf("authorize: %v %v", resp, err)
	}
	loc := resp.Header.Get("Location")
	code := loc[strings.Index(loc, "code=")+5:]
	code, _, _ = strings.Cut(code, "&")
	req, _ := http.NewRequest(http.MethodPost, f.URL+"/login/oauth/access_token",
		strings.NewReader(`{"client_id":"cid","client_secret":"csec","code":"`+code+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	c := ghClient(t, f.URL, out["access_token"])
	u, _, err := c.Users.Get(context.Background(), "")
	if err != nil || u.GetLogin() != "octo" {
		t.Fatalf("user: %v %v", u.GetLogin(), err)
	}
	orgs, _, err := c.Organizations.List(context.Background(), "", nil)
	if err != nil || len(orgs) != 2 {
		t.Errorf("orgs %v %v", orgs, err)
	}
	if r, _, err := c.Repositories.Get(context.Background(), "acme", "vite-spa"); err != nil || !r.GetPermissions().GetAdmin() {
		t.Errorf("user's repo permissions: %v %v", r.GetPermissions(), err)
	}
}

func TestConfig(t *testing.T) {
	c, err := configFromEnv(func(string) string { return "" })
	if err != nil || c.addr != ":8080" || c.appID != 1001 || c.user != "e2e-admin" || len(c.userOrgs) != 1 || c.userOrgs[0] != "acme" {
		t.Errorf("defaults: %+v %v", c, err)
	}
	if _, err := configFromEnv(func(k string) string {
		if k == "PLOYD_FAKE_APP_ID" {
			return "x"
		}
		return ""
	}); err == nil {
		t.Error("bad app id accepted")
	}
	if _, err := parsePrivateKey([]byte("nope")); err == nil {
		t.Error("garbage key accepted")
	}
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	if got, err := parsePrivateKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})); err != nil || !got.Equal(k) {
		t.Errorf("PKCS#8: %v", err)
	}
}

func keys(m map[string][]byte) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}
