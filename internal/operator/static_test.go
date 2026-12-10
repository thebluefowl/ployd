// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"testing"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// WP-15: a Next.js release's static manifest becomes the edge's mounts
// (/_next/static/ and each listed public file), its route timeout and
// grace come from the release, and the plan's framework counts.
func TestNodeServerSpecStatic(t *testing.T) {
	img, key, timeout := "r@sha256:00", "manifests/rel_01.json", int32(120)
	got := nodeServerSpec(ProjectRow{}, ReleaseRow{ImageRef: &img, StaticManifestKey: &key, RouteTimeoutSeconds: &timeout,
		ResolvedConfig: map[string]any{"framework": "nextjs", "staticPaths": []any{"/favicon.ico", "/_next/static/x", "/dir/", 3, "/robots.txt"},
			"server": map[string]any{"routeTimeoutSeconds": float64(120)}}})
	want := []v1alpha1.StaticMount{{PathPrefix: "/_next/static/", ManifestKey: key}, {PathPrefix: "/favicon.ico", ManifestKey: key},
		{PathPrefix: "/robots.txt", ManifestKey: key}}
	if len(got.StaticMounts) != len(want) {
		t.Fatalf("mounts %+v", got.StaticMounts)
	}
	for i := range want {
		if got.StaticMounts[i] != want[i] {
			t.Fatalf("mounts %+v", got.StaticMounts)
		}
	}
	if got.RouteTimeoutSeconds != 120 || *got.TerminationGracePeriodSeconds != GraceNextJS {
		t.Fatalf("spec %+v", got)
	}
	// The plan's resolved grace wins over the framework default.
	got = nodeServerSpec(ProjectRow{}, ReleaseRow{ImageRef: &img, ResolvedConfig: map[string]any{"framework": "nestjs",
		"server": map[string]any{"shutdownGraceSeconds": float64(45)}}})
	if got.StaticMounts != nil || got.RouteTimeoutSeconds != 0 || *got.TerminationGracePeriodSeconds != 45 {
		t.Fatalf("spec %+v", got)
	}
}
