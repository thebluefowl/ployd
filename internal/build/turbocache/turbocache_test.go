// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package turbocache_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/build/turbocache"
)

const (
	teamA = "team_01jf3v8k2m4n6p8r0s2t4v6x8a"
	teamB = "team_01jf3v8k2m4n6p8r0s2t4v6x8b"
)

var key = bytes.Repeat([]byte{7}, 32)

func do(t *testing.T, srv *httptest.Server, method, path, team, token string, body []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path+"?teamId="+team, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestCache(t *testing.T) {
	srv := httptest.NewServer(turbocache.Handler(objstore.NewMemory(), key))
	defer srv.Close()
	a, b := turbocache.Token(key, teamA), turbocache.Token(key, teamB)
	art := "/v8/artifacts/0123456789abcdef"

	if c, _ := do(t, srv, "GET", art, teamA, a, nil); c != 404 {
		t.Fatalf("miss = %d", c)
	}
	if c, _ := do(t, srv, "HEAD", art, teamA, a, nil); c != 404 {
		t.Fatalf("head miss = %d", c)
	}
	if c, _ := do(t, srv, "PUT", art, teamA, a, []byte("tar")); c != 202 {
		t.Fatalf("put = %d", c)
	}
	if c, body := do(t, srv, "GET", art, teamA, a, nil); c != 200 || string(body) != "tar" {
		t.Fatalf("hit = %d %q", c, body)
	}
	if c, _ := do(t, srv, "HEAD", art, teamA, a, nil); c != 200 {
		t.Fatalf("head hit = %d", c)
	}
	if c, _ := do(t, srv, "GET", "/v8/artifacts/status", teamA, a, nil); c != 200 {
		t.Fatalf("status = %d", c)
	}
	if c, _ := do(t, srv, "POST", "/v8/artifacts/events", teamA, a, []byte("[]")); c != 200 {
		t.Fatalf("events = %d", c)
	}
	// Auth: no token, a wrong token, another team's token for this team.
	for name, tok := range map[string]string{"none": "", "wrong": "nope", "other team": b} {
		if c, _ := do(t, srv, "GET", art, teamA, tok, nil); c != 403 {
			t.Errorf("%s token = %d", name, c)
		}
	}
	// Isolation: team B, with its own token, does not see A's artifact.
	if c, _ := do(t, srv, "GET", art, teamB, b, nil); c != 404 {
		t.Fatalf("cross-team read = %d", c)
	}
	if c, _ := do(t, srv, "GET", "/v8/artifacts/..%2Fx", teamA, a, nil); c != 400 && c != 404 {
		t.Fatalf("bad hash = %d", c)
	}
}
