// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
)

const pgURL = "postgres://app:Hunter2Pw@db.example.com:5432/main?sslmode=require&password=Hunter2Q"

// WP-23 acceptance: credentials are never returned in plain text, by any
// operation, and saving asks for a reachability test.
func TestDbConnectionsNeverReturnCredentials(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	secretFree := func(what string, b []byte) {
		t.Helper()
		for _, s := range []string{"Hunter2", "Tok3nSecret", "Tok4New"} {
			if strings.Contains(string(b), s) {
				t.Fatalf("%s returned a credential: %s", what, b)
			}
		}
	}

	var c apiv1.DbConnection
	code, b := alice.do("POST", "/teams/"+team.Id+"/db-connections", map[string]any{"name": "main", "engine": "postgres", "url": pgURL}, &c)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, b)
	}
	secretFree("create", b)
	if c.Host != "db.example.com:5432" || *c.Username != "app" || *c.Database != "main" || c.TlsMode != "require" ||
		c.Check.State != apiv1.DbCheckStatePending || *c.RedactedUrl != "postgres://app@db.example.com:5432/main" {
		t.Fatalf("created: %+v", c)
	}
	if n := e.count(`SELECT count(*) FROM db_connections WHERE id = $1 AND check_requested_at IS NOT NULL`, c.Id); n != 1 {
		t.Fatal("no reachability test requested on save")
	}
	stored, err := e.store.DBConnections.GetWithSecrets(e.ctx, c.Id)
	if err != nil || stored.URL != pgURL {
		t.Fatalf("stored %v", err)
	}
	var rest apiv1.DbConnection
	code, b = alice.do("POST", "/teams/"+team.Id+"/db-connections", map[string]any{"name": "cache", "engine": "redis_rest",
		"url": "https://eu1-cache.example.io", "token": "Tok3nSecret"}, &rest)
	if code != http.StatusCreated || !*rest.HasToken {
		t.Fatalf("redis_rest: %d %s", code, b)
	}
	secretFree("create redis_rest", b)

	code, b = alice.do("GET", "/teams/"+team.Id+"/db-connections", nil, nil)
	if code != http.StatusOK || !strings.Contains(string(b), "eu1-cache.example.io") {
		t.Fatalf("list: %d %s", code, b)
	}
	secretFree("list", b)
	code, b = alice.do("GET", "/db-connections/"+c.Id, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %s", code, b)
	}
	secretFree("get", b)

	// A bad URL is refused without quoting it.
	code, b = alice.do("POST", "/teams/"+team.Id+"/db-connections", map[string]any{"name": "bad", "engine": "postgres",
		"url": "postgres://app:Hunter2%zz@db/app"}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad url: %d %s", code, b)
	}
	secretFree("bad url", b)
	for _, body := range []map[string]any{
		{"name": "x", "engine": "redis_rest", "url": "https://eu1-cache.example.io"},
		{"name": "x", "engine": "oracle", "url": "oracle://db"},
		{"name": "Bad Name", "engine": "postgres", "url": "postgres://db/app"},
		{"name": "x", "engine": "postgres", "url": "postgres://db/app", "tlsMode": "sometimes"},
	} {
		if code, b := alice.do("POST", "/teams/"+team.Id+"/db-connections", body, nil); code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", body, code, b)
		}
	}
	if code, b := alice.do("POST", "/teams/"+team.Id+"/db-connections", map[string]any{"name": "main", "engine": "postgres",
		"url": "postgres://db/app"}, nil); code != http.StatusConflict {
		t.Fatalf("same name: %d %s", code, b)
	}

	// The test finished; renaming does not ask for another, a new token does.
	pending := func(id string) bool {
		return e.count(`SELECT count(*) FROM db_connections WHERE id = $1 AND check_requested_at IS NOT NULL`, id) == 1
	}
	got, _ := e.store.DBConnections.Get(e.ctx, rest.Id)
	if _, err := e.store.DBConnections.FinishCheck(e.ctx, rest.Id, *got.CheckRequestedAt, true, "x reachable, TLS offered", time.Now()); err != nil {
		t.Fatal(err)
	}
	code, b = alice.do("PATCH", "/db-connections/"+rest.Id, map[string]any{"name": "kv"}, &rest)
	if code != http.StatusOK || rest.Name != "kv" || pending(rest.Id) || rest.Check.State != apiv1.DbCheckStateOk {
		t.Fatalf("rename: %d %s", code, b)
	}
	code, b = alice.do("PATCH", "/db-connections/"+rest.Id, map[string]any{"token": "Tok4New"}, &rest)
	if code != http.StatusOK || !pending(rest.Id) || rest.Check.State != apiv1.DbCheckStatePending {
		t.Fatalf("new token: %d %s", code, b)
	}
	secretFree("update", b)
	if s, _ := e.store.DBConnections.GetWithSecrets(e.ctx, rest.Id); s.Token != "Tok4New" {
		t.Fatal("token not updated")
	}
	if code, b := alice.do("PATCH", "/db-connections/"+rest.Id, map[string]any{"token": ""}, nil); code != http.StatusBadRequest {
		t.Fatalf("removing the token of a redis_rest connection: %d %s", code, b)
	}
	got, _ = e.store.DBConnections.Get(e.ctx, c.Id)
	if _, err := e.store.DBConnections.FinishCheck(e.ctx, c.Id, *got.CheckRequestedAt, false, "refused", time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, b := alice.do("POST", "/db-connections/"+c.Id+"/test", nil, &c); code != http.StatusAccepted ||
		c.Check.State != apiv1.DbCheckStatePending || !pending(c.Id) {
		t.Fatalf("test: %d %s", code, b)
	}

	// The audit log records connections without their secrets.
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action LIKE 'db_connection.%' AND details::text ~ 'Hunter2|Tok3n|Tok4'`); n != 0 {
		t.Fatal("a credential reached the audit log")
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'db_connection.create'`); n != 2 {
		t.Fatalf("%d create audits", n)
	}

	// A Developer (no secrets:production) cannot change connections.
	bob := e.signedIn("bob")
	if code, b := bob.do("POST", "/teams/"+team.Id+"/db-connections", map[string]any{"name": "x", "engine": "postgres",
		"url": "postgres://db/app"}, nil); code != http.StatusForbidden {
		t.Fatalf("developer: %d %s", code, b)
	}
	if code, b := bob.do("GET", "/db-connections/"+c.Id, nil, nil); code != http.StatusOK {
		t.Fatalf("developer reading: %d %s", code, b)
	}
	if code, b := alice.do("DELETE", "/db-connections/"+c.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
}

// WP-23 acceptance: a linked connection appears as an env var in the next
// deploy (the runtime env ployd-operator materialises into the
// environment's Secret), per scope.
func TestDbLinksBecomeRuntimeEnv(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	bob := e.signedIn("bob") // Developer: secrets:preview only
	team := defaultTeam(t, alice)
	p := e.createProject(alice, team.Id, repo, inst)

	mkConn := func(name, engine, url, token string) apiv1.DbConnection {
		var c apiv1.DbConnection
		body := map[string]any{"name": name, "engine": engine, "url": url}
		if token != "" {
			body["token"] = token
		}
		if code, b := alice.do("POST", "/teams/"+team.Id+"/db-connections", body, &c); code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", name, code, b)
		}
		return c
	}
	prod := mkConn("prod", "postgres", "postgres://app:pw@prod.example.com/app", "")
	previews := mkConn("previews", "postgres", "postgres://app:pw@previews.example.com/app?sslmode=disable", "")
	feat := mkConn("feature", "postgres", "postgres://app:pw@feature.example.com/app", "")
	kv := mkConn("kv", "redis_rest", "https://kv.example.io", "kvtoken")

	link := func(c *client, conn, scope, name string) (int, []byte) {
		body := map[string]any{"dbConnectionId": conn, "scope": scope}
		if name != "" {
			body["envVarName"] = name
		}
		return c.do("POST", "/projects/"+p.Id+"/db-links", body, nil)
	}
	if code, b := link(bob, prod.Id, "production", ""); code != http.StatusForbidden {
		t.Fatalf("developer linking production: %d %s", code, b)
	}
	if code, b := link(alice, prod.Id, "production", ""); code != http.StatusCreated {
		t.Fatalf("link prod: %d %s", code, b)
	}
	if code, b := link(bob, previews.Id, "preview", ""); code != http.StatusCreated {
		t.Fatalf("developer linking previews: %d %s", code, b)
	}
	if code, b := link(alice, feat.Id, "branch:feature", ""); code != http.StatusCreated {
		t.Fatalf("link branch: %d %s", code, b)
	}
	var kvLink apiv1.DbLink
	if code, b := alice.do("POST", "/projects/"+p.Id+"/db-links", map[string]any{"dbConnectionId": kv.Id, "scope": "production"}, &kvLink); code != http.StatusCreated ||
		kvLink.EnvVarName != "UPSTASH_REDIS_REST_URL" || *kvLink.TokenEnvVarName != "UPSTASH_REDIS_REST_TOKEN" {
		t.Fatalf("link kv: %d %s", code, b)
	}
	// The same variable twice in a scope, or one an env var already sets,
	// is refused.
	if code, b := link(alice, feat.Id, "production", "DATABASE_URL"); code != http.StatusConflict {
		t.Fatalf("DATABASE_URL twice: %d %s", code, b)
	}
	if code, b := link(alice, feat.Id, "production", "UPSTASH_REDIS_REST_TOKEN"); code != http.StatusConflict {
		t.Fatalf("the token variable: %d %s", code, b)
	}
	alice.do("POST", "/projects/"+p.Id+"/env-vars", apiv1.EnvVarCreate{Key: "OTHER_DB", Value: new("x"), Kind: "runtime", Scope: "production"}, nil)
	if code, b := link(alice, feat.Id, "production", "OTHER_DB"); code != http.StatusConflict {
		t.Fatalf("hidden by an env var: %d %s", code, b)
	}
	for _, name := range []string{"PLOYD_DB", "1DB"} {
		if code, b := link(alice, feat.Id, "production", name); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, code, b)
		}
	}
	// Another team's connection is unknown here.
	other, err := e.store.Teams.Create(e.ctx, db.Team{Slug: "other", Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := e.store.DBConnections.Create(e.ctx, db.DBConnection{TeamID: other.ID, Name: "theirs", Engine: "postgres",
		URL: "postgres://x@theirs.example.com/app"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if code, b := link(alice, foreign.ID, "production", "THEIRS"); code != http.StatusNotFound {
		t.Fatalf("foreign connection: %d %s", code, b)
	}

	var list struct {
		Items []apiv1.DbLink `json:"items"`
	}
	if code, b := bob.do("GET", "/projects/"+p.Id+"/db-links", nil, &list); code != http.StatusOK || len(list.Items) != 4 {
		t.Fatalf("list: %d %s", code, b)
	}

	// What the environments' pods get at their next deploy.
	op := &operator.Store{DB: e.store}
	prj, err := op.Project(e.ctx, p.Id)
	if err != nil {
		t.Fatal(err)
	}
	feature, other2 := "feature", "other"
	env := func(kind string, branch *string) map[string]string {
		got, err := op.RuntimeEnv(e.ctx, prj, operator.EnvironmentRow{Kind: kind, RefBranch: branch})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := env("production", nil); got["DATABASE_URL"] != "postgres://app:pw@prod.example.com/app?sslmode=require" ||
		got["UPSTASH_REDIS_REST_URL"] != "https://kv.example.io" || got["UPSTASH_REDIS_REST_TOKEN"] != "kvtoken" || got["OTHER_DB"] != "x" {
		t.Fatalf("production: %v", got)
	}
	if got := env("preview", &other2); got["DATABASE_URL"] != "postgres://app:pw@previews.example.com/app?sslmode=disable" ||
		got["UPSTASH_REDIS_REST_TOKEN"] != "" {
		t.Fatalf("preview: %v", got)
	}
	if got := env("preview", &feature); got["DATABASE_URL"] != "postgres://app:pw@feature.example.com/app?sslmode=require" {
		t.Fatalf("branch preview: %v", got)
	}

	// A changed URL is what the next deploy gets; an unlinked one is gone.
	if code, b := alice.do("PATCH", "/db-connections/"+prod.Id, map[string]any{"url": "postgres://app:pw2@prod2.example.com/app"}, nil); code != http.StatusOK {
		t.Fatalf("update: %d %s", code, b)
	}
	if got := env("production", nil); got["DATABASE_URL"] != "postgres://app:pw2@prod2.example.com/app?sslmode=require" {
		t.Fatalf("after update: %v", got)
	}
	if code, b := alice.do("DELETE", "/db-links/"+kvLink.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("unlink: %d %s", code, b)
	}
	if got := env("production", nil); got["UPSTASH_REDIS_REST_URL"] != "" || got["UPSTASH_REDIS_REST_TOKEN"] != "" {
		t.Fatalf("after unlink: %v", got)
	}
	// Deleting a connection removes its links.
	if code, b := alice.do("DELETE", "/db-connections/"+feat.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
	if got := env("preview", &feature); got["DATABASE_URL"] != "postgres://app:pw@previews.example.com/app?sslmode=disable" {
		t.Fatalf("after deleting the branch database: %v", got)
	}
}
