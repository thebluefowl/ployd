// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"reflect"
	"testing"
)

func TestMatchPattern(t *testing.T) {
	match := func(p, path string) ([]param, bool) { return matchPattern(p, path, nil) }
	if p, ok := match("/a/b", "/a/b"); !ok || len(p) != 0 {
		t.Error("/a/b")
	}
	for _, c := range [][2]string{{"/a/b", "/a/c"}, {"/a/b", "/a/b/c"}, {"/u/:id", "/u/"}, {"/api/*", "/apix"}} {
		if _, ok := match(c[0], c[1]); ok {
			t.Errorf("%s matched %s", c[0], c[1])
		}
	}
	p, ok := match("/u/:id/x", "/u/42/x")
	if !ok || !reflect.DeepEqual(p, []param{{"id", "42"}}) {
		t.Errorf("/u/:id/x: %v %v", p, ok)
	}
	p, ok = match("/api/*", "/api/v1/users")
	if !ok || !reflect.DeepEqual(p, []param{{"splat", "v1/users"}}) {
		t.Errorf("/api/*: %v %v", p, ok)
	}
	for _, c := range [][2]string{{"/api/*", "/api"}, {"/*", "/anything/at/all"}} {
		if _, ok := match(c[0], c[1]); !ok {
			t.Errorf("%s did not match %s", c[0], c[1])
		}
	}
}

func TestSubstitute(t *testing.T) {
	p := []param{{"id", "7"}, {"identity", "me"}, {"splat", "a/b"}}
	mustEq(t, "substitute", substitute("/x/:identity/:id/:splat", p), "/x/me/7/a/b")
}

func TestManifestReaderToleratesNewFields(t *testing.T) {
	m, err := ParseManifest([]byte(`{"version":1,"releaseId":"rel_x","files":{},"routes":[],"headers":[],
		"redirects":[],"fallback":null,"somethingNew":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.publicEnv() != nil {
		t.Error("public env should be off")
	}
}

func TestManifestRejectsUnsupported(t *testing.T) {
	for _, doc := range []string{`{"version":2,"releaseId":"r"}`, `{"version":1}`, `{"version":1,"releaseId":"r","files":{"/a":null}}`, `nope`} {
		if _, err := ParseManifest([]byte(doc)); err == nil {
			t.Errorf("%s was accepted", doc)
		}
	}
}
