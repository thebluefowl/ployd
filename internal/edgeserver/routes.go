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
// node-server the edge has a part in:
//   - one with a static manifest (WP-15: Next.js _next/static and public/),
//     whose static mounts' paths the Gateway sends to the edge (the
//     release's resolved_config lists the public files, "staticPaths");
//   - every preview (WP-14): the Gateway sends all of a server-app
//     preview's requests to the edge, which protects it, proxies to its
//     Service and wakes it when it sleeps.
//
// Plus each one's verified custom domains.
const serverRoutesSQL = `
SELECT e.id, e.kind, e.hostname, p.id, p.team_id, p.protect_previews, p.protect_production, t.namespace, r.id,
       COALESCE(r.static_manifest_key, ''), COALESCE(r.route_timeout_seconds, 0),
       COALESCE(r.resolved_config -> 'staticPaths', '[]'::jsonb), e.state, e.asleep,
       COALESCE((SELECT array_agg(d.hostname ORDER BY d.hostname) FROM domains d
                 WHERE d.environment_id = e.id AND d.verification_state = 'verified' AND d.tls_state = 'issued'), '{}')
FROM environments e
JOIN projects p ON p.id = e.project_id
JOIN teams t ON t.id = p.team_id
JOIN releases r ON r.id = e.current_release_id
WHERE e.state <> 'deleted' AND r.workload IN ('node-server', 'image', 'stateful')
  AND (r.static_manifest_key IS NOT NULL OR e.kind = 'preview' OR p.protect_production)`

// ServerState is what the edge does with a server-app preview's request
// (edge.proto ServerState): forward it (RUNNING), hold it and send Wake
// (SLEEPING), hold it (WAKING), or serve the queued page (QUEUED).
// Production server apps are always RUNNING.
func ServerState(kind, state string, asleep bool) edgev1.ServerState {
	if kind != "preview" {
		return edgev1.ServerState_SERVER_STATE_RUNNING
	}
	switch {
	case state == "queued":
		return edgev1.ServerState_SERVER_STATE_QUEUED
	case asleep:
		return edgev1.ServerState_SERVER_STATE_SLEEPING
	case state == "waking", state == "sleeping":
		// Woken in Postgres, pods not ready yet.
		return edgev1.ServerState_SERVER_STATE_WAKING
	default:
		return edgev1.ServerState_SERVER_STATE_RUNNING
	}
}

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

// loadServerRoutes adds the node-server environments the edge has a part
// in. An unprotected production one is not behind the edge: its pages come
// from the pods straight through the Gateway, and the edge serves only its
// build assets. A preview's every request passes the edge, and so does a
// protected production's (the operator routes it there), so both are
// protected there exactly like an SPA environment.
func loadServerRoutes(ctx context.Context, q db.DBTX, out map[string]*edgev1.Route) error {
	rows, err := q.Query(ctx, serverRoutesSQL)
	if err != nil {
		return fmt.Errorf("edgeserver: load server routes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			envID, kind, host, projectID, teamID, namespace, releaseID, key, state string
			protectPreview, protectProd, asleep                                    bool
			timeout                                                                int32
			pathsJSON                                                              []byte
			domains                                                                []string
		)
		if err := rows.Scan(&envID, &kind, &host, &projectID, &teamID, &protectPreview, &protectProd, &namespace, &releaseID,
			&key, &timeout, &pathsJSON, &state, &asleep, &domains); err != nil {
			return fmt.Errorf("edgeserver: scan server route: %w", err)
		}
		var mounts []*edgev1.StaticMount
		if key != "" {
			var paths []any
			_ = json.Unmarshal(pathsJSON, &paths)
			mounts = []*edgev1.StaticMount{{PathPrefix: StaticPrefix, ManifestKey: key}}
			for _, v := range paths {
				if p, ok := v.(string); ok && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, StaticPrefix) &&
					!strings.HasSuffix(p, "/") && len(mounts) < 64 {
					mounts = append(mounts, &edgev1.StaticMount{PathPrefix: p, ManifestKey: key})
				}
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
				State:               ServerState(kind, state, asleep),
				StaticMounts:        mounts,
				RouteTimeoutSeconds: uint32(max(timeout, 0)), //nolint:gosec // non-negative
			}},
		}
		switch kind {
		case "production":
			r.Kind = edgev1.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION
			if protectProd {
				r.Protection = &edgev1.Protection{Enabled: true, TeamId: teamID}
			}
		case "preview":
			r.Kind = edgev1.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW
			if protectPreview {
				r.Protection = &edgev1.Protection{Enabled: true, TeamId: teamID}
			}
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
