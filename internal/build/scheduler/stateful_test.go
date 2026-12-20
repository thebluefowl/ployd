// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package scheduler_test

import (
	"context"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/buildtest"
)

const (
	statefulTail = "[stateful]\nsize = \"2Gi\"\nmount_path = \"/data\"\n"
	sidecarToml  = "[[sidecars]]\nname = \"proxy\"\nimage = \"registry.example.com/acme/proxy:2\"\nports = [9000]\n"
)

// WP-29: a stateful project from an [image] publishes a stateful release
// with no build pod, and its sidecar's tag is pinned to a digest.
func TestStatefulImageBuildPinsSidecars(t *testing.T) {
	f, resolved := imageFx(t, "registry.example.com/acme")
	b := f.queue("main", nil, 1, buildtest.TarGz(t, map[string]string{"ployd.toml": imageToml + statefulTail + sidecarToml}), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" || len(f.runner.started()) != 0 || *resolved != 2 {
		t.Fatalf("build %+v pods %d resolved %d", j, len(f.runner.started()), *resolved)
	}
	rel, err := f.store.Releases.Get(context.Background(), *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Workload != "stateful" || rel.ImageRef == nil || *rel.ImageRef != imageRepo+"@"+imageDig {
		t.Fatalf("release %+v", rel)
	}
	sc, _ := rel.ResolvedConfig["sidecars"].([]any)
	if len(sc) != 1 || sc[0].(map[string]any)["pinned"] != "registry.example.com/acme/proxy@"+imageDig {
		t.Fatalf("sidecars %v", rel.ResolvedConfig["sidecars"])
	}
	if st, _ := rel.ResolvedConfig["stateful"].(map[string]any); st["size"] != "2Gi" || st["mountPath"] != "/data" {
		t.Fatalf("stateful %v", rel.ResolvedConfig["stateful"])
	}
}

// A sidecar from a registry outside the allowlist fails the build, even
// when the main image is allowed.
func TestSidecarRegistryRefused(t *testing.T) {
	f, _ := imageFx(t, "registry.example.com/acme/app")
	b := f.queue("main", nil, 1, buildtest.TarGz(t, map[string]string{"ployd.toml": imageToml + sidecarToml}), false)
	f.tick()
	if j := f.job(b.ID); j.Status != "failed" || !strings.Contains(*j.FailureReason, "sidecar proxy") {
		t.Fatalf("build %+v", j)
	}
}

// A built stateful app runs its server image like a node-server's.
func TestStatefulBuildPublishesStatefulRelease(t *testing.T) {
	f := serverFx(t)
	b := f.queue("main", nil, 1, buildtest.TarGz(t, map[string]string{
		"package.json": `{"scripts":{"start":"node server.js"},"dependencies":{"express":"5"}}`, "package-lock.json": `{}`,
		"ployd.toml": statefulTail}), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" || len(f.runner.started()) != 1 {
		t.Fatalf("build %+v", j)
	}
	rel, err := f.store.Releases.Get(context.Background(), *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Workload != "stateful" || rel.ImageRef == nil || !strings.HasSuffix(*rel.ImageRef, "@"+testDigest) {
		t.Fatalf("release %+v", rel)
	}
}
