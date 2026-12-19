// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"strings"
	"testing"

	pb "github.com/thebluefowl/ployd/internal/edge/v1"
)

func serverRoute(host, key string, extra ...string) *pb.Route {
	mounts := []*pb.StaticMount{{PathPrefix: "/_next/static/", ManifestKey: key}}
	for _, f := range extra {
		mounts = append(mounts, &pb.StaticMount{PathPrefix: f, ManifestKey: key})
	}
	return &pb.Route{
		Hostname: host, TeamId: "team_x", ProjectId: "prj_x", EnvironmentId: "env_srv",
		Kind: pb.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION, ReleaseId: "rel_srv",
		Target: &pb.Route_Server{Server: &pb.ServerTarget{
			ServiceHost: "env-srv.ployd-t-acme.svc.cluster.local", ServicePort: 80,
			State: pb.ServerState_SERVER_STATE_RUNNING, StaticMounts: mounts, RouteTimeoutSeconds: 120,
		}},
	}
}

// A server app's static mounts (Next.js _next/static and public/ files) are
// served from the release's manifest; any other path of that hostname is the
// app's, never the edge's.
func TestServerStaticMountsAreServedFromTheManifest(t *testing.T) {
	s := newStore()
	key := s.release(rel("next"), files{
		"/_next/static/abc/_buildManifest.js": "self.__BUILD_MANIFEST={}",
		"/_next/static/chunks/app/page-1.js":  "chunk",
		"/robots.txt":                         "User-agent: *",
		"/index.html":                         "<html>not served for a server app</html>",
	}, nil, map[string]any{"fallback": nil, "headers": []any{map[string]any{
		"source": "/_next/static/*", "headers": map[string]string{"Cache-Control": "public, max-age=31536000, immutable"}}}})
	e := newEdge(t, s, serverRoute("web.test", key, "/robots.txt"))

	chunk := get(e, "web.test", "/_next/static/chunks/app/page-1.js")
	mustEq(t, "chunk status", chunk.status, 200)
	mustEq(t, "chunk body", chunk.body, "chunk")
	mustEq(t, "cache-control", chunk.h("cache-control"), "public, max-age=31536000, immutable")
	robots := get(e, "web.test", "/robots.txt")
	mustEq(t, "robots status", robots.status, 200)
	mustEq(t, "robots body", robots.body, "User-agent: *")

	// A missing asset is a 404, never an SPA fallback.
	mustEq(t, "missing", get(e, "web.test", "/_next/static/chunks/gone.js").status, 404)
	// Paths outside the mounts are the app's: the edge serves none of them,
	// not even a file the manifest holds.
	for _, p := range []string{"/", "/index.html", "/api/health", "/robots.txt/x", "/_next/data/x.json"} {
		g := get(e, "web.test", p)
		mustEq(t, p, g.status, 404)
		if strings.Contains(g.body, "not served for a server app") {
			t.Errorf("%s served the manifest's index.html", p)
		}
	}
	mustEq(t, "POST", do(e, "POST", "web.test", "/_next/static/chunks/app/page-1.js").status, 405)
}
