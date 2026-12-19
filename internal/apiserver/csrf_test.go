// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckCSRF(t *testing.T) {
	s := &Server{cfg: Config{PublicURL: "https://ployd.example.com"}}
	const jsonCT = "application/json"
	cases := []struct {
		name    string
		method  string
		hdr     map[string]string
		body    string
		refused bool
	}{
		{"get is safe", "GET", map[string]string{"Origin": "https://evil.test"}, "", false},
		{"bearer is exempt", "POST", map[string]string{"Authorization": "Bearer x", "Origin": "https://evil.test"}, "{}", false},
		{"same origin", "POST", map[string]string{"Origin": "https://ployd.example.com", "Content-Type": jsonCT}, "{}", false},
		{"other origin", "POST", map[string]string{"Origin": "https://app.example.com", "Content-Type": jsonCT}, "{}", true},
		{"fetch metadata cross-site", "POST", map[string]string{"Sec-Fetch-Site": "same-site", "Content-Type": jsonCT}, "{}", true},
		{"fetch metadata same-origin", "DELETE", map[string]string{"Sec-Fetch-Site": "same-origin"}, "", false},
		{"text/plain body", "POST", map[string]string{"Origin": "https://ployd.example.com", "Content-Type": "text/plain"}, "{}", true},
		{"no browser headers", "POST", map[string]string{"Content-Type": jsonCT}, "{}", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "/api/v1/x", strings.NewReader(c.body))
		for k, v := range c.hdr {
			r.Header.Set(k, v)
		}
		if err := s.checkCSRF(r); (err != nil) != c.refused {
			t.Errorf("%s: err = %v, want refused=%v", c.name, err, c.refused)
		}
	}
}
