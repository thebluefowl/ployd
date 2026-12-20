// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
	"github.com/thebluefowl/ployd/migrations"
)

const (
	webhookSecret = "whsec-test"
	mainDomain    = "apps.test"
)

// env is one API server over a fresh database and a fake GitHub.
type env struct {
	t       *testing.T
	ctx     context.Context
	store   *db.Store
	gh      *fakegh.Server
	api     *apiserver.Server
	srv     *httptest.Server
	install *apiserver.StaticInstall
	router  routers.Router
}

func newEnv(t *testing.T) *env { t.Helper(); return newEnvWith(t, nil) }

// newEnvWith lets a test complete the server's Config (e.g. Jobs) before
// the server starts.
func newEnvWith(t *testing.T, configure func(*apiserver.Config)) *env {
	t.Helper()
	ctx := context.Background()
	url := dbtest.NewDatabase(t)
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	keys, err := envelope.NewStaticKeys("k1", map[string][]byte{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, url, envelope.NewLocal(keys))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	gh := fakegh.New(fakegh.Options{WebhookSecret: webhookSecret})
	t.Cleanup(gh.Close)
	client, err := apiserver.NewGitHub(apiserver.GitHubConfig{APIURL: gh.URL, WebURL: gh.URL, AppID: gh.AppID(),
		PrivateKeyPEM: gh.PrivateKeyPEM(), ClientID: "client-id", ClientSecret: "client-secret"})
	if err != nil {
		t.Fatal(err)
	}
	install := apiserver.NewStaticInstall(apiserver.InstallInfo{MainDomain: mainDomain, PlatformAdmins: []string{"root"}, ExternalStores: []string{"vault"}})
	cfg := apiserver.Config{Store: store, GitHub: client, Install: install,
		WebhookSecret: webhookSecret, InsecureCookies: true}
	if configure != nil {
		configure(&cfg)
	}
	api, err := apiserver.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	gh.SetWebhook(srv.URL+"/api/v1/github/webhook", webhookSecret)

	spec, err := apiv1.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	spec.Servers = openapi3.Servers{{URL: srv.URL + "/api/v1"}}
	router, err := legacy.NewRouter(spec)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, ctx: ctx, store: store, gh: gh, api: api, srv: srv, install: install, router: router}
}

// allowOrgs sets the sign-in rules.
func (e *env) allowOrgs(orgs ...string) {
	e.t.Helper()
	st, err := e.store.Settings.Get(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	st.SignIn.GithubOrganizations = orgs
	if _, err := e.store.Settings.Put(e.ctx, st); err != nil {
		e.t.Fatal(err)
	}
}

// client is a browser (cookie jar) or a token holder.
type client struct {
	e     *env
	http  *http.Client
	token string
}

func (e *env) browser() *client {
	jar, _ := cookiejar.New(nil)
	return &client{e: e, http: &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		// Follow the OAuth dance; stop when sent back to the dashboard.
		if !strings.HasPrefix(req.URL.Path, "/api/v1/") && !strings.HasPrefix(req.URL.Path, "/login/oauth/") {
			return http.ErrUseLastResponse
		}
		return nil
	}}}
}

func (e *env) bearer(token string) *client {
	return &client{e: e, http: &http.Client{}, token: token}
}

// signIn runs the OAuth flow as GitHub user login and returns the final
// redirect target.
func (c *client) signIn(login, redirectTo string) string {
	c.e.t.Helper()
	c.e.gh.SignIn(login)
	resp, err := c.http.Get(c.e.srv.URL + "/api/v1/auth/github/login?redirect_to=" + url.QueryEscape(redirectTo))
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		b, _ := io.ReadAll(resp.Body)
		c.e.t.Fatalf("sign-in ended with %d: %s", resp.StatusCode, b)
	}
	return resp.Header.Get("Location")
}

// do sends a request, validates the response against the OpenAPI spec and
// decodes the JSON body into out (when not nil).
func (c *client) do(method, path string, body any, out any) (int, []byte) {
	c.e.t.Helper()
	var rd io.Reader
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(c.e.ctx, method, c.e.srv.URL+"/api/v1"+path, rd)
	if err != nil {
		c.e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	c.e.validate(req, raw, resp, b)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			c.e.t.Fatalf("%s %s: decode %s: %v", method, path, b, err)
		}
	}
	return resp.StatusCode, b
}

// validate checks a response against the spec's declared response for
// its status (bodies of undeclared statuses must still be the standard
// error).
func (e *env) validate(req *http.Request, reqBody []byte, resp *http.Response, body []byte) {
	e.t.Helper()
	r2 := req.Clone(e.ctx)
	r2.Body = io.NopCloser(bytes.NewReader(reqBody))
	route, params, err := e.router.FindRoute(r2)
	if err != nil {
		e.t.Fatalf("%s %s: no route in the spec: %v", req.Method, req.URL.Path, err)
	}
	in := &openapi3filter.RequestValidationInput{Request: r2, PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc}}
	if resp.StatusCode >= 300 {
		var eb struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if resp.StatusCode != http.StatusFound && (json.Unmarshal(body, &eb) != nil || eb.Error.Code == "" || eb.Error.Message == "") {
			e.t.Fatalf("%s %s: %d without the standard error body: %s", req.Method, req.URL.Path, resp.StatusCode, body)
		}
		if _, declared := route.Operation.Responses.Map()[itoa(resp.StatusCode)]; !declared {
			return
		}
	}
	out := &openapi3filter.ResponseValidationInput{RequestValidationInput: in, Status: resp.StatusCode,
		Header: resp.Header, Body: io.NopCloser(bytes.NewReader(body)),
		Options: &openapi3filter.Options{IncludeResponseStatus: true}}
	if err := openapi3filter.ValidateResponse(e.ctx, out); err != nil {
		e.t.Fatalf("%s %s: response does not match the spec: %v\n%s", req.Method, req.URL.Path, err, body)
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

// errCode is the error code of an error body.
func errCode(b []byte) string {
	var eb struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.Unmarshal(b, &eb)
	return eb.Error.Code
}

// validateEvent checks v against contracts/events.schema.json.
func validateEvent(t *testing.T, v any) {
	{
		t.Helper()
		b, err := contracts.FS.ReadFile(contracts.EventsSchema)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		c := jsonschema.NewCompiler()
		c.AssertFormat()
		if err := c.AddResource("events.schema.json", doc); err != nil {
			t.Fatal(err)
		}
		s, err := c.Compile("events.schema.json")
		if err != nil {
			t.Fatal(err)
		}
		j, _ := json.Marshal(v)
		inst, _ := jsonschema.UnmarshalJSON(bytes.NewReader(j))
		if err := s.Validate(inst); err != nil {
			t.Fatalf("event does not match events.schema.json: %v\n%s", err, j)
		}
	}
}

// count runs a count(*) query.
func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.store.Pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}
