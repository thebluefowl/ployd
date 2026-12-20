// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthEndpoints(t *testing.T) {
	srv := httptest.NewServer(handler(nil, nil))
	defer srv.Close()
	for _, path := range []string{"/healthz", "/readyz", "/version"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	resp, err := http.Post(srv.URL+"/healthz", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /healthz: %d", resp.StatusCode)
	}
}

func TestReadyzFailsWithoutDatabase(t *testing.T) {
	srv := httptest.NewServer(handler(nil, func(context.Context) error { return errors.New("down") }))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("/readyz with the database down: %d", resp.StatusCode)
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{"PLOYD_DATABASE_URL": "postgres://x", "PLOYD_GITHUB_APP_ID": "42",
		"PLOYD_PLATFORM_ADMINS": " a@x.io , octocat ", "PLOYD_MAIN_DOMAIN": "Apps.Example.COM"}
	c, err := configFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHub.AppID != 42 || len(c.PlatformAdmins) != 2 || c.MainDomain != "apps.example.com" ||
		c.GRPCAddr != ":9090" || c.S3.Bucket != "ployd" || c.GitHub.WebURL != "https://github.com" {
		t.Fatalf("config: %+v", c)
	}
	if _, err := configFromEnv(func(string) string { return "" }); err == nil {
		t.Fatal("missing PLOYD_DATABASE_URL accepted")
	}
}

func TestConfigOIDCFromEnv(t *testing.T) {
	env := map[string]string{"PLOYD_DATABASE_URL": "postgres://x", "PLOYD_OIDC_ISSUER": "https://id.example",
		"PLOYD_OIDC_CLIENT_ID": "ployd", "PLOYD_OIDC_SCOPES": "email, groups",
		"PLOYD_OIDC_TEAM_MAPPING": `[{"group":"eng","team":"default","role":"owner"}]`}
	c, err := configFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.OIDC == nil || c.OIDC.Issuer != "https://id.example" || len(c.OIDC.Scopes) != 2 ||
		len(c.OIDC.TeamMapping) != 1 || c.OIDC.TeamMapping[0].Role != "owner" {
		t.Fatalf("oidc config: %+v", c.OIDC)
	}
	env["PLOYD_OIDC_TEAM_MAPPING"] = "[{}]"
	if _, err := configFromEnv(func(k string) string { return env[k] }); err == nil {
		t.Fatal("bad team mapping accepted")
	}
	delete(env, "PLOYD_OIDC_CLIENT_ID")
	env["PLOYD_OIDC_TEAM_MAPPING"] = ""
	if _, err := configFromEnv(func(k string) string { return env[k] }); err == nil {
		t.Fatal("OIDC without a client ID accepted")
	}
	delete(env, "PLOYD_OIDC_ISSUER")
	if c, err := configFromEnv(func(k string) string { return env[k] }); err != nil || c.OIDC != nil {
		t.Fatalf("OIDC off: %+v %v", c.OIDC, err)
	}
}

func TestHandlerPassesPrometheusAlertsToTheAPI(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) })
	srv := httptest.NewServer(handler(api, nil))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/api/v2/alerts", "application/json", strings.NewReader("[]"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/v2/alerts: %d", resp.StatusCode)
	}
}
