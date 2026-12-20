// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package scheduler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/plan"
)

const wantDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// A registry that answers 401 with a bearer challenge, hands out an
// anonymous token and then the digest: what Docker Hub and GHCR do.
func TestResolveDigestAnonymousToken(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.URL.Query().Get("scope") != "repository:acme/app:pull" {
				http.Error(w, "scope", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"token":"t0"}`))
		case r.Header.Get("Authorization") != "Bearer t0":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:acme/app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodHead && r.URL.Path == "/v2/acme/app/manifests/1.0":
			w.Header().Set("Docker-Content-Digest", wantDigest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	ref, err := plan.ParseImageRef(host + "/acme/app:1.0")
	if err != nil {
		t.Fatal(err)
	}
	got, err := resolveDigest(context.Background(), srv.Client(), ref)
	if err != nil || got != wantDigest {
		t.Fatalf("%q %v", got, err)
	}
	ref.Tag = "missing"
	if _, err := resolveDigest(context.Background(), srv.Client(), ref); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err %v", err)
	}
}
