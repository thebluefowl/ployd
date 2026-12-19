// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

func TestPublicEnvIsServedAndInjectedOnlyWhenSet(t *testing.T) {
	s := newStore()
	html := "<!doctype html><html><head><title>t</title></head><body>x</body></html>"
	key := s.release(rel("env"), files{"/index.html": html},
		encodings{"/index.html": {"br": "BR"}},
		map[string]any{"publicEnv": map[string]string{"API_URL": "https://api.example.com", "FLAG": "</script>"}})
	emptyEnv := s.release(rel("noenv"), files{"/index.html": html}, nil, map[string]any{"publicEnv": map[string]string{}})
	e := newEdge(t, s, spaRoute("env.test", "e1", key), spaRoute("noenv.test", "e2", emptyEnv))

	js := get(e, "env.test", "/__ployd/env.js")
	mustEq(t, "status", js.status, 200)
	mustEq(t, "content-type", js.h("content-type"), "text/javascript; charset=utf-8")
	mustEq(t, "cache-control", js.h("cache-control"), "no-cache")
	if !strings.Contains(js.body, `"API_URL":"https://api.example.com"`) {
		t.Errorf("env.js = %q", js.body)
	}
	if strings.Contains(js.body, "</script>") {
		t.Error("env.js can close a script element")
	}
	again := do(e, "GET", "env.test", "/__ployd/env.js", "if-none-match", js.h("etag"))
	mustEq(t, "revalidated", again.status, 304)

	// The HTML gets the script tag in <head>, a different ETag, and no
	// precompressed variant (its bytes changed).
	page := do(e, "GET", "env.test", "/deep/link", "accept-encoding", "br")
	mustEq(t, "page status", page.status, 200)
	if !strings.Contains(page.body, `<head><script src="/__ployd/env.js"></script><title>`) {
		t.Errorf("page = %q", page.body)
	}
	mustEq(t, "content-encoding", page.h("content-encoding"), "")
	if page.h("etag") == `"`+blobHash([]byte(html))+`"` {
		t.Error("env page kept the plain ETag")
	}
	mustEq(t, "content-length", page.h("content-length"), strconv.Itoa(len(page.body)))
	head := do(e, "HEAD", "env.test", "/deep/link")
	mustEq(t, "HEAD content-length", head.h("content-length"), strconv.Itoa(len(page.body)))

	// An empty publicEnv is off (opt-in).
	mustEq(t, "no env.js", get(e, "noenv.test", "/__ployd/env.js").status, 404)
	mustEq(t, "plain html", do(e, "GET", "noenv.test", "/", "accept-encoding", "br").body, html)
}

func TestHashedAssetsOfPreviousReleasesStill200(t *testing.T) {
	s := newStore()
	var keys []string
	for i := range 5 {
		keys = append(keys, s.release(rel(fmt.Sprintf("r%d", i)), files{
			"/index.html":                         fmt.Sprintf("<html><head></head>release %d</html>", i),
			fmt.Sprintf("/assets/chunk-%d.js", i): fmt.Sprintf("chunk %d", i),
			fmt.Sprintf("/only-%d.html", i):       "old page",
			fmt.Sprintf("/gone-%d.txt", i):        "deleted later",
		}, nil, nil))
	}
	e := newEdge(t, s, spaRoute("app.test", "e", keys[0]))
	mustEq(t, "chunk 0", get(e, "app.test", "/assets/chunk-0.js").status, 200)

	// Deploy release 4; releases 3, 2, 1 are the previous three.
	e.Routes.Update(&pb.RouteUpdate{Revision: 2, Hostname: "app.test",
		Route: spaRoute("app.test", "e", keys[4], keys[3], keys[2], keys[1])})
	if !strings.Contains(get(e, "app.test", "/").body, "release 4") {
		t.Error("release 4 not served")
	}
	for i := 1; i <= 4; i++ {
		g := get(e, "app.test", fmt.Sprintf("/assets/chunk-%d.js", i))
		mustEq(t, "status", g.status, 200)
		mustEq(t, "body", g.body, fmt.Sprintf("chunk %d", i))
		mustEq(t, "cache-control", g.h("cache-control"), "public, max-age=31536000, immutable")
	}
	// Older than three releases back: gone. HTML of an old release is never
	// served from it, nor are removed files that are not content-hashed.
	mustEq(t, "chunk 0 gone", get(e, "app.test", "/assets/chunk-0.js").status, 404)
	mustEq(t, "old html", get(e, "app.test", "/only-3.html").status, 404)
	mustEq(t, "old txt", get(e, "app.test", "/gone-3.txt").status, 404)
}

func TestServesAfterRestartWithControlPlaneDown(t *testing.T) {
	dir := t.TempDir()
	s := newStore()
	key := s.release(rel("lkg"), files{
		"/index.html":    "<html><head></head>last known good</html>",
		"/assets/x-1.js": "x",
	}, nil, nil)
	{
		// A replica that got its map over the stream (no routes/current.json
		// in storage) and served once.
		e, err := New(t.Context(), Config{Store: s, StateDir: dir, MemoryBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		e.Apply(&pb.SessionResponse{Msg: &pb.SessionResponse_Snapshot{Snapshot: snapshot(9, spaRoute("lkg.test", "e", key))}})
		mustEq(t, "index", get(e, "lkg.test", "/").status, 200)
		mustEq(t, "asset", get(e, "lkg.test", "/assets/x-1.js").status, 200)
		waitFor(t, func() bool {
			blobs, _ := os.ReadDir(filepath.Join(dir, "cache", "blobs"))
			snap := LoadDisk(dir)
			return snap != nil && snap.Revision == 9 && len(blobs) >= 2
		})
		e.Close()
	}
	// Restart: ployd-api is down (nothing connects), routes/current.json
	// does not exist.
	e, err := New(t.Context(), Config{Store: s, StateDir: dir, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	if !e.Routes.IsLoaded() {
		t.Fatal("not ready after restart")
	}
	mustEq(t, "revision", e.Routes.Current().Revision, 9)
	g := get(e, "lkg.test", "/some/route")
	mustEq(t, "status", g.status, 200)
	if !strings.Contains(g.body, "last known good") {
		t.Errorf("body = %q", g.body)
	}

	// Even object storage gone: the disk cache has the manifest and blobs.
	e, err = New(t.Context(), Config{Store: newStore(), StateDir: dir, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	if !strings.Contains(get(e, "lkg.test", "/").body, "last known good") {
		t.Error("index not served from disk")
	}
	mustEq(t, "asset from disk", get(e, "lkg.test", "/assets/x-1.js").body, "x")
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 100 {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func TestColdStartReadsRoutesCurrentJSON(t *testing.T) {
	s := newStore()
	key := s.release(rel("cold"), files{"/index.html": "<html><head></head>from storage</html>"}, nil, nil)
	s.put(RoutesKey, []byte(fmt.Sprintf(`{
	  "revision": "12", "generatedAt": "2026-12-08T10:00:00Z",
	  "routes": [{"hostname": "cold.test", "teamId": "t", "projectId": "p", "environmentId": "e",
	    "kind": "ENVIRONMENT_KIND_PRODUCTION", "releaseId": %q, "spa": {"manifestKey": %q}}]}`, rel("cold"), key)))
	e, err := New(t.Context(), Config{Store: s, StateDir: t.TempDir(), MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	if !e.Routes.IsLoaded() {
		t.Fatal("not ready")
	}
	mustEq(t, "revision", e.Routes.Current().Revision, 12)
	if !strings.Contains(get(e, "cold.test", "/").body, "from storage") {
		t.Error("index not served")
	}
}

func TestNotReadyUntilAMapIsLoaded(t *testing.T) {
	// Storage unreachable and nothing on disk: not ready.
	down := newStore()
	down.fail = errors.New("connection refused")
	e, err := New(t.Context(), Config{Store: down, MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if e.Routes.IsLoaded() {
		t.Error("ready with no route map")
	}
	// A fresh install (no routes/current.json) is ready with an empty map.
	e, err = New(t.Context(), Config{Store: newStore(), MemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if !e.Routes.IsLoaded() {
		t.Error("fresh install not ready")
	}
}

func TestInvalidateForgetsTheManifest(t *testing.T) {
	s := newStore()
	key := s.release(rel("inv"), files{"/index.html": "<html><head></head>v1</html>"}, nil, nil)
	e := newEdge(t, s, spaRoute("inv.test", "e", key))
	get(e, "inv.test", "/")
	e.Apply(&pb.SessionResponse{Msg: &pb.SessionResponse_Invalidate{Invalidate: &pb.Invalidate{Hostname: "INV.test", Revision: 2}}})
	get(e, "inv.test", "/")
	mustEq(t, "manifest reads", s.gets[key], 2)
}

func TestUnavailableWhenTheStoreIsDown(t *testing.T) {
	s := newStore()
	key := s.release(rel("down"), files{"/index.html": "<html></html>"}, nil, nil)
	e := newEdge(t, s, spaRoute("down.test", "e", key))
	s.fail = errors.New("boom")
	g := get(e, "down.test", "/")
	mustEq(t, "status", g.status, 503)
	mustEq(t, "retry-after", g.h("retry-after"), "5")
	mustEq(t, "no etag leaked", g.h("etag"), "")
}
