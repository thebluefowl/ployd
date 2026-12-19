// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

// conformanceFile is the edge's answer for every case: history fallback,
// cache rules, ETags, encodings, redirects, rewrites and headers.
const conformanceFile = "testdata/conformance.json"

type conformanceCase struct {
	Name         string            `json:"name"`
	Method       string            `json:"method"`
	Host         string            `json:"host"`
	Path         string            `json:"path"`
	Request      map[string]string `json:"request"`
	Status       int               `json:"status"`
	Headers      map[string]string `json:"headers"`
	Absent       []string          `json:"absent"`
	Body         *string           `json:"body"`
	BodyContains string            `json:"bodyContains"`
	BodyNot      string            `json:"bodyNotContains"`
}

func TestConformanceTable(t *testing.T) {
	raw, err := os.ReadFile(conformanceFile)
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Files     files             `json:"files"`
		Encodings encodings         `json:"encodings"`
		Manifest  map[string]any    `json:"manifest"`
		Cases     []conformanceCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	const host = "spa.example.test"
	s := newStore()
	key := s.release(rel("conf"), table.Files, table.Encodings, table.Manifest)
	e := newEdge(t, s, spaRoute(host, "env_1", key))

	fill := func(v string) string {
		for p, body := range table.Files {
			v = strings.ReplaceAll(v, "{etag:"+p+"}", `"`+blobHash([]byte(body))+`"`)
		}
		return v
	}
	if len(table.Cases) < 30 {
		t.Fatalf("only %d cases", len(table.Cases))
	}
	for _, c := range table.Cases {
		t.Run(c.Name, func(t *testing.T) {
			method, h := c.Method, c.Host
			if method == "" {
				method = "GET"
			}
			if h == "" {
				h = host
			}
			var hdrs []string
			for k, v := range c.Request {
				hdrs = append(hdrs, k, fill(v))
			}
			g := do(e, method, h, c.Path, hdrs...)
			mustEq(t, "status", g.status, c.Status)
			for k, v := range c.Headers {
				mustEq(t, k, g.h(k), fill(v))
			}
			for _, k := range c.Absent {
				if _, ok := g.header[http.CanonicalHeaderKey(k)]; ok {
					t.Errorf("%s present: %q", k, g.h(k))
				}
			}
			if c.Body != nil {
				mustEq(t, "body", g.body, *c.Body)
			}
			if !strings.Contains(g.body, c.BodyContains) {
				t.Errorf("body %q lacks %q", g.body, c.BodyContains)
			}
			if c.BodyNot != "" && strings.Contains(g.body, c.BodyNot) {
				t.Errorf("body %q has %q", g.body, c.BodyNot)
			}
		})
	}
}
