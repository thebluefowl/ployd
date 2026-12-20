// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package obsauth is how ployd-api authenticates to an external Loki or
// Prometheus (WP-28, observability.auth): a bearer token or basic auth, and
// a CA that signed the endpoint's certificate.
package obsauth

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"time"
)

// Auth is the credentials; the zero value (or nil) sends none.
type Auth struct {
	Token, Username, Password string
	// TLS trusts the CA in PLOYD_OBSERVABILITY_CA_FILE besides the system's.
	TLS *tls.Config
}

// FromEnv reads PLOYD_OBSERVABILITY_TOKEN (bearer), else
// PLOYD_OBSERVABILITY_USERNAME and _PASSWORD (basic), and
// PLOYD_OBSERVABILITY_CA_FILE (PEM).
func FromEnv(get func(string) string) (*Auth, error) {
	a := &Auth{Token: get("PLOYD_OBSERVABILITY_TOKEN"), Username: get("PLOYD_OBSERVABILITY_USERNAME"),
		Password: get("PLOYD_OBSERVABILITY_PASSWORD")}
	if f := get("PLOYD_OBSERVABILITY_CA_FILE"); f != "" {
		pem, err := os.ReadFile(f) //nolint:gosec // a path the operator of the install sets
		if err != nil {
			return nil, fmt.Errorf("PLOYD_OBSERVABILITY_CA_FILE: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("PLOYD_OBSERVABILITY_CA_FILE %s holds no PEM certificate", f)
		}
		a.TLS = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return a, nil
}

// Header is the Authorization header (empty without credentials).
func (a *Auth) Header() http.Header {
	h := http.Header{}
	switch {
	case a == nil:
	case a.Token != "":
		h.Set("Authorization", "Bearer "+a.Token)
	case a.Username != "":
		r := &http.Request{Header: h}
		r.SetBasicAuth(a.Username, a.Password)
	}
	return h
}

// Client is an HTTP client that authenticates every request.
func (a *Auth) Client(timeout time.Duration) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	if a != nil {
		base.TLSClientConfig = a.TLS
	}
	return &http.Client{Timeout: timeout, Transport: roundTripper{base, a.Header()}}
}

type roundTripper struct {
	next   http.RoundTripper
	header http.Header
}

func (t roundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.header {
		r.Header[k] = v
	}
	return t.next.RoundTrip(r)
}
