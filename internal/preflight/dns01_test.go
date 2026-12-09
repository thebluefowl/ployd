// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeCloudflare answers /user/tokens/verify and /zones?name= for one token.
func fakeCloudflare(t *testing.T, token, status string, zones ...string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(code int, ok bool, result any) {
			w.WriteHeader(code)
			body := map[string]any{"success": ok, "result": result, "errors": []any{}}
			if !ok {
				body["errors"] = []any{map[string]any{"code": 1000, "message": "Invalid API Token"}}
			}
			_ = json.NewEncoder(w).Encode(body)
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			write(401, false, nil)
			return
		}
		switch r.URL.Path {
		case "/user/tokens/verify":
			write(200, true, map[string]any{"id": "tok", "status": status})
		case "/zones":
			var out []any
			for _, z := range zones {
				if z == r.URL.Query().Get("name") {
					out = append(out, map[string]any{"name": z, "status": "active"})
				}
			}
			write(200, true, out)
		default:
			write(404, false, nil)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestCloudflareDNS01(t *testing.T) {
	api := fakeCloudflare(t, "good", "active", "example.com", "preview.dev")
	run := func(c CloudflareDNS01) Result {
		c.Enabled, c.APIURL = true, api
		return c.Run(context.Background())
	}
	res := run(CloudflareDNS01{Token: "good", Domains: []string{"apps.example.com", "preview.dev."}})
	if res.Status != Pass || len(res.Details) != 2 || !strings.Contains(res.Details[0], "zone example.com") {
		t.Fatalf("good token: %s %q %v", res.Status, res.Message, res.Details)
	}
	if res := run(CloudflareDNS01{Token: "bad", Domains: []string{"example.com"}}); res.Status != Fail || !strings.Contains(res.Message, "Invalid API Token") {
		t.Fatalf("bad token: %v", res)
	}
	if res := run(CloudflareDNS01{Token: "good", Domains: []string{"apps.other.org"}}); res.Status != Fail || !strings.Contains(res.Message, "cannot see a Cloudflare zone") {
		t.Fatalf("zone not visible: %v", res)
	}
	if res := run(CloudflareDNS01{Domains: []string{"example.com"}}); res.Status != Fail || !strings.Contains(res.Message, "no Cloudflare API token") {
		t.Fatalf("no token: %v", res)
	}
	if res := run(CloudflareDNS01{TokenErr: errors.New("secret not found")}); res.Status != Fail {
		t.Fatalf("unreadable token: %v", res)
	}
	if res := run(CloudflareDNS01{Token: "good"}); res.Status != Warn {
		t.Fatalf("no domains: %v", res)
	}
	disabled := fakeCloudflare(t, "good", "disabled")
	if res := (&CloudflareDNS01{Enabled: true, APIURL: disabled, Token: "good"}).Run(context.Background()); res.Status != Fail || !strings.Contains(res.Message, "not active") {
		t.Fatalf("disabled token: %v", res)
	}
	if res := (&CloudflareDNS01{}).Run(context.Background()); res.Status != Skip {
		t.Fatalf("not ACME: %v", res)
	}
}
