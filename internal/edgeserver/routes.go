// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
)

// maxPrevious is how many earlier manifests a SPA route carries
// (edge.proto SpaTarget.previous_manifest_keys).
const maxPrevious = 3

// routesSQL lists every live environment serving a SPA release, plus its
// verified custom domains. The manifest of a rollback release is the one of
// the release it reuses (rolled_back_from, followed to the original
// deploy), since a rollback uploads nothing. Server-app workloads arrive
// with WP-13.
const routesSQL = `
WITH RECURSIVE origin AS (
    SELECT r.id AS release_id, r.id AS artifact_id, r.rolled_back_from, 0 AS depth
    FROM releases r
    WHERE r.environment_id IN (SELECT id FROM environments WHERE current_release_id IS NOT NULL AND state <> 'deleted')
  UNION ALL
    SELECT o.release_id, p.id, p.rolled_back_from, o.depth + 1
    FROM origin o JOIN releases p ON p.id = o.rolled_back_from
    WHERE o.depth < 50
),
artifact AS (
    SELECT DISTINCT ON (release_id) release_id, artifact_id
    FROM origin ORDER BY release_id, depth DESC
)
SELECT e.id, e.kind, e.hostname, p.id, p.team_id, p.protect_production, p.protect_previews,
       r.id, a.artifact_id,
       COALESCE((SELECT array_agg(pa.artifact_id ORDER BY pr.created_at DESC, pr.id DESC)
                 FROM (SELECT id, created_at FROM releases
                       WHERE environment_id = e.id AND workload = 'spa' AND (created_at, id) < (r.created_at, r.id)
                       ORDER BY created_at DESC, id DESC LIMIT 8) pr
                 JOIN artifact pa ON pa.release_id = pr.id), '{}'),
       COALESCE((SELECT array_agg(d.hostname ORDER BY d.hostname) FROM domains d
                 WHERE d.environment_id = e.id AND d.verification_state = 'verified' AND d.tls_state = 'issued'), '{}')
FROM environments e
JOIN projects p ON p.id = e.project_id
JOIN releases r ON r.id = e.current_release_id
JOIN artifact a ON a.release_id = r.id
WHERE e.state <> 'deleted' AND r.workload = 'spa'`

// serverRoutesSQL lists every live environment whose current release is a
// node-server with a static manifest (WP-15: Next.js _next/static and
// public/), plus its verified custom domains. The Gateway sends only the
// static mounts' paths of these hostnames to the edge; the release's
// resolved_config lists the public files ("staticPaths").
const serverRoutesSQL = `
SELECT e.id, e.kind, e.hostname, p.id, p.team_id, t.namespace, r.id, r.static_manifest_key,
       COALESCE(r.route_timeout_seconds, 0), COALESCE(r.resolved_config -> 'staticPaths', '[]'::jsonb),
       COALESCE((SELECT array_agg(d.hostname ORDER BY d.hostname) FROM domains d
                 WHERE d.environment_id = e.id AND d.verification_state = 'verified' AND d.tls_state = 'issued'), '{}')
FROM environments e
JOIN projects p ON p.id = e.project_id
JOIN teams t ON t.id = p.team_id
JOIN releases r ON r.id = e.current_release_id
WHERE e.state <> 'deleted' AND r.workload = 'node-server' AND r.static_manifest_key IS NOT NULL`

// StaticPrefix is the path prefix of Next.js's build assets.
const StaticPrefix = "/_next/static/"

// LoadRoutes computes the route map from Postgres: hostname → Route.
func LoadRoutes(ctx context.Context, q db.DBTX) (map[string]*edgev1.Route, error) {
	out := map[string]*edgev1.Route{}
	if err := loadServerRoutes(ctx, q, out); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, routesSQL)
	if err != nil {
		return nil, fmt.Errorf("edgeserver: load routes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			envID, kind, host, projectID, teamID, releaseID, artifactID string
			protectProd, protectPreview                                 bool
			prev, domains                                               []string
		)
		if err := rows.Scan(&envID, &kind, &host, &projectID, &teamID, &protectProd, &protectPreview,
			&releaseID, &artifactID, &prev, &domains); err != nil {
			return nil, fmt.Errorf("edgeserver: scan route: %w", err)
		}
		cur := manifestKey(artifactID)
		var prevKeys []string
		for _, id := range prev {
			k := manifestKey(id)
			if k != cur && !contains(prevKeys, k) {
				prevKeys = append(prevKeys, k)
			}
			if len(prevKeys) == maxPrevious {
				break
			}
		}
		r := &edgev1.Route{
			TeamId:        teamID,
			ProjectId:     projectID,
			EnvironmentId: envID,
			ReleaseId:     releaseID,
			Target:        &edgev1.Route_Spa{Spa: &edgev1.SpaTarget{ManifestKey: cur, PreviousManifestKeys: prevKeys}},
		}
		protected := protectProd
		switch kind {
		case "production":
			r.Kind = edgev1.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION
		case "preview":
			r.Kind = edgev1.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW
			protected = protectPreview
		}
		if protected {
			r.Protection = &edgev1.Protection{Enabled: true, TeamId: teamID}
		}
		for _, h := range append([]string{host}, domains...) {
			rr := proto.Clone(r).(*edgev1.Route)
			rr.Hostname = h
			out[h] = rr
		}
	}
	return out, rows.Err()
}

// loadServerRoutes adds the node-server environments the edge serves
// static files for. They are not protected by the edge: their pages come
// from the pods straight through the Gateway, and the edge serves only
// their build assets.
func loadServerRoutes(ctx context.Context, q db.DBTX, out map[string]*edgev1.Route) error {
	rows, err := q.Query(ctx, serverRoutesSQL)
	if err != nil {
		return fmt.Errorf("edgeserver: load server routes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			envID, kind, host, projectID, teamID, namespace, releaseID, key string
			timeout                                                         int32
			pathsJSON                                                       []byte
			domains                                                         []string
		)
		if err := rows.Scan(&envID, &kind, &host, &projectID, &teamID, &namespace, &releaseID, &key, &timeout,
			&pathsJSON, &domains); err != nil {
			return fmt.Errorf("edgeserver: scan server route: %w", err)
		}
		var paths []any
		_ = json.Unmarshal(pathsJSON, &paths)
		mounts := []*edgev1.StaticMount{{PathPrefix: StaticPrefix, ManifestKey: key}}
		for _, v := range paths {
			if p, ok := v.(string); ok && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, StaticPrefix) &&
				!strings.HasSuffix(p, "/") && len(mounts) < 64 {
				mounts = append(mounts, &edgev1.StaticMount{PathPrefix: p, ManifestKey: key})
			}
		}
		r := &edgev1.Route{
			TeamId:        teamID,
			ProjectId:     projectID,
			EnvironmentId: envID,
			ReleaseId:     releaseID,
			Target: &edgev1.Route_Server{Server: &edgev1.ServerTarget{
				ServiceHost:         strings.ReplaceAll(envID, "_", "-") + "." + namespace + ".svc.cluster.local",
				ServicePort:         80,
				State:               edgev1.ServerState_SERVER_STATE_RUNNING,
				StaticMounts:        mounts,
				RouteTimeoutSeconds: uint32(max(timeout, 0)), //nolint:gosec // non-negative
			}},
		}
		switch kind {
		case "production":
			r.Kind = edgev1.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION
		case "preview":
			r.Kind = edgev1.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW
		}
		for _, h := range append([]string{host}, domains...) {
			rr := proto.Clone(r).(*edgev1.Route)
			rr.Hostname = h
			out[h] = rr
		}
	}
	return rows.Err()
}

func manifestKey(releaseID string) string { return "manifests/" + releaseID + ".json" }

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// sortedRoutes returns the routes ordered by hostname.
func sortedRoutes(m map[string]*edgev1.Route) []*edgev1.Route {
	out := make([]*edgev1.Route, 0, len(m))
	for _, r := range m {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetHostname() < out[j].GetHostname() })
	return out
}

// SnapshotJSON is the routes/current.json form of a snapshot: protojson
// (contracts/routes.schema.json), with `routes` present even when empty.
func SnapshotJSON(s *edgev1.RouteSnapshot) ([]byte, error) {
	b, err := protojson.MarshalOptions{Indent: "  "}.Marshal(s)
	if err != nil {
		return nil, err
	}
	if len(s.GetRoutes()) > 0 {
		return b, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	m["routes"] = json.RawMessage("[]")
	return json.MarshalIndent(m, "", "  ")
}
