// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package obsauth_test

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/obsauth"
)

func TestClientAuthenticates(t *testing.T) {
	var got string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.crt")
	cert := srv.Certificate()
	pem := "-----BEGIN CERTIFICATE-----\n" + wrap(cert.Raw) + "-----END CERTIFICATE-----\n"
	if err := os.WriteFile(ca, []byte(pem), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"bearer": {map[string]string{"PLOYD_OBSERVABILITY_TOKEN": "tok", "PLOYD_OBSERVABILITY_USERNAME": "u"}, "Bearer tok"},
		"basic":  {map[string]string{"PLOYD_OBSERVABILITY_USERNAME": "u", "PLOYD_OBSERVABILITY_PASSWORD": "p"}, "Basic dTpw"},
		"none":   {map[string]string{}, ""},
	} {
		tc.env["PLOYD_OBSERVABILITY_CA_FILE"] = ca // the test server's certificate is signed by no system CA
		a, err := obsauth.FromEnv(func(k string) string { return tc.env[k] })
		if err != nil {
			t.Fatal(err)
		}
		got = "unset"
		resp, err := a.Client(5 * time.Second).Get(srv.URL)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_ = resp.Body.Close()
		if got != tc.want {
			t.Fatalf("%s: Authorization %q, want %q", name, got, tc.want)
		}
	}
	// Without the CA the endpoint's certificate is refused.
	if _, err := (*obsauth.Auth)(nil).Client(5 * time.Second).Get(srv.URL); err == nil {
		t.Fatal("an unknown CA was trusted")
	}
	if _, err := obsauth.FromEnv(func(string) string { return filepath.Join(t.TempDir(), "missing") }); err == nil {
		t.Fatal("a missing CA file was accepted")
	}
}

func wrap(der []byte) string {
	s := base64.StdEncoding.EncodeToString(der)
	out := ""
	for len(s) > 64 {
		out, s = out+s[:64]+"\n", s[64:]
	}
	return out + s + "\n"
}
