// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"

	"github.com/thebluefowl/ployd/internal/build/objstore"
)

// memStore is an in-memory Store; a non-nil fail makes every Get fail.
type memStore struct {
	mu   sync.Mutex
	objs map[string][]byte
	mod  map[string]time.Time
	gets map[string]int
	fail error
	// noConditional makes PutIfAbsent behave like a store without
	// If-None-Match support.
	noConditional bool
}

func newStore() *memStore {
	return &memStore{objs: map[string][]byte{}, mod: map[string]time.Time{}, gets: map[string]int{}}
}

func (s *memStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objs[key]
	return ok
}

func (s *memStore) Put(_ context.Context, key string, b []byte, _ string) error {
	s.put(key, b)
	return nil
}

func (s *memStore) PutIfAbsent(_ context.Context, key string, b []byte, _ string) error {
	if s.noConditional {
		return objstore.ErrNoConditionalPut
	}
	if s.has(key) {
		return objstore.ErrExists
	}
	s.put(key, b)
	return nil
}

func (s *memStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objs, key)
	delete(s.mod, key)
	return nil
}

func (s *memStore) List(_ context.Context, prefix string) ([]objstore.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []objstore.Object
	for k := range s.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, objstore.Object{Key: k, Modified: s.mod[k]})
		}
	}
	return out, nil
}

func (s *memStore) Get(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets[key]++
	if s.fail != nil {
		return nil, s.fail
	}
	b, ok := s.objs[key]
	if !ok {
		return nil, objstore.ErrNotFound
	}
	return b, nil
}

func (s *memStore) put(key string, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key] = b
	s.mod[key] = time.Now()
}

func (s *memStore) putBlob(b []byte) string {
	h := blobHash(b)
	s.put("blobs/"+h, b)
	return h
}

func contentType(p string) string {
	switch path.Ext(p) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}

// rel is a release id the schema accepts, from a short tag.
func rel(tag string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(tag) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return "rel_" + (b.String() + strings.Repeat("0", 26))[:26]
}

type (
	files     map[string]string
	encodings map[string]map[string]string
)

// release uploads files and their encodings and writes manifests/<id>.json
// with extra merged in. It returns the manifest key.
func (s *memStore) release(id string, f files, enc encodings, extra map[string]any) string {
	entries := map[string]any{}
	for p, body := range f {
		encs := []any{}
		for name, b := range enc[p] {
			encs = append(encs, map[string]any{"encoding": name, "hash": s.putBlob([]byte(b)), "size": len(b)})
		}
		entries[p] = map[string]any{"hash": s.putBlob([]byte(body)), "size": len(body),
			"contentType": contentType(p), "encodings": encs}
	}
	m := map[string]any{
		"version": 1, "releaseId": id, "createdAt": "2026-12-08T00:00:00Z", "files": entries,
		"routes": []any{}, "headers": []any{}, "redirects": []any{}, "fallback": "/index.html",
	}
	for k, v := range extra {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	key := "manifests/" + id + ".json"
	s.put(key, b)
	return key
}

func spaRoute(host, env, key string, previous ...string) *pb.Route {
	return &pb.Route{
		Hostname: host, TeamId: "team_1", ProjectId: "prj_1", EnvironmentId: env,
		Kind:      pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION,
		ReleaseId: strings.TrimSuffix(strings.TrimPrefix(key, "manifests/"), ".json"),
		Target: &pb.Route_Spa{Spa: &pb.SpaTarget{
			ManifestKey: key, PreviousManifestKeys: previous,
		}},
	}
}

func snapshot(rev uint64, routes ...*pb.Route) *pb.RouteSnapshot {
	return &pb.RouteSnapshot{Revision: rev, Routes: routes}
}

// newEdge is an Edge over s with no state dir and a 1 MiB cache.
func newEdge(t *testing.T, s *memStore, routes ...*pb.Route) *Edge {
	t.Helper()
	return newEdgeWith(t, Config{Store: s, MemoryBytes: 1 << 20}, snapshot(1, routes...))
}

// newEdgeWith is an Edge for cfg whose route map is snap.
func newEdgeWith(t *testing.T, cfg Config, snap *pb.RouteSnapshot) *Edge {
	t.Helper()
	e, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	e.Routes.Install(TableFromSnapshot(snap))
	return e
}

type got struct {
	status int
	header http.Header
	body   string
}

func (g got) h(name string) string { return g.header.Get(name) }

func do(e *Edge, method, host, target string, hdrs ...string) got {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	for i := 0; i+1 < len(hdrs); i += 2 {
		req.Header.Set(hdrs[i], hdrs[i+1])
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return got{res.StatusCode, res.Header, string(b)}
}

func get(e *Edge, host, target string) got { return do(e, "GET", host, target) }

func mustEq[T comparable](t *testing.T, what string, have, want T) {
	t.Helper()
	if have != want {
		t.Errorf("%s = %v, want %v", what, have, want)
	}
}
