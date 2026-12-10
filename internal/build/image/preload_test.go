// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package image_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/image"
)

// The embedded copies are packages/functions/preload's files, byte for
// byte (`make generate` copies them).
func TestPreloadMatchesPackage(t *testing.T) {
	for _, name := range []string{"core.cjs", "index.cjs"} {
		pkg, err := os.ReadFile(filepath.Join("..", "..", "..", "packages", "functions", "preload", name))
		if err != nil {
			t.Fatal(err)
		}
		cp, err := os.ReadFile(filepath.Join("preload", name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(pkg, cp) {
			t.Errorf("internal/build/image/preload/%s differs from packages/functions/preload/%s: run make generate", name, name)
		}
	}
}

// WP-16: every server image carries the preload and loads it through
// NODE_OPTIONS (the plan's deploy variables are the image's ENV).
func TestBuildImageAddsThePreload(t *testing.T) {
	work := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	f := &fake{}
	b := &image.BuildKit{WorkDir: work, Run: f.run}
	if _, err := b.BuildImage(context.Background(), serverPlan(), src, "r/x:1"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"core.cjs", "index.cjs"} {
		if _, err := os.Stat(filepath.Join(src, "apps", "api", ".ployd", "functions", name)); err != nil {
			t.Errorf("preload file %s not in the build context: %v", name, err)
		}
	}
	// The app runs as uid 1000, not the build's user: the preload must be
	// readable by anyone, its directories searchable.
	for _, rel := range []string{".ployd", ".ployd/functions", ".ployd/functions/index.cjs", ".ployd/functions/core.cjs"} {
		fi, err := os.Stat(filepath.Join(src, "apps", "api", filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o004)
		if fi.IsDir() {
			want = 0o005
		}
		if fi.Mode().Perm()&want != want {
			t.Errorf("%s is %v: other users cannot read it", rel, fi.Mode().Perm())
		}
	}
	var p struct {
		Deploy struct {
			StartCommand string            `json:"startCommand"`
			Variables    map[string]string `json:"variables"`
		} `json:"deploy"`
	}
	b2, err := os.ReadFile(filepath.Join(work, image.PlanFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b2, &p); err != nil {
		t.Fatal(err)
	}
	if got := p.Deploy.Variables["NODE_OPTIONS"]; got != "--require /app/.ployd/functions/index.cjs" {
		t.Errorf("NODE_OPTIONS %q", got)
	}
	if p.Deploy.Variables["NODE_ENV"] != "production" || p.Deploy.StartCommand != "node server.js" {
		t.Errorf("the rest of the plan changed: %+v", p.Deploy)
	}
}

func TestAddPreloadEnvKeepsExistingOptions(t *testing.T) {
	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, []byte(`{"deploy":{"variables":{"NODE_OPTIONS":"--max-old-space-size=400"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 { // idempotent
		if err := image.AddPreloadEnv(planPath); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(planPath)
	if !bytes.Contains(b, []byte(`"NODE_OPTIONS": "--require /app/.ployd/functions/index.cjs --max-old-space-size=400"`)) {
		t.Errorf("plan %s", b)
	}
}

func TestNoPreload(t *testing.T) {
	work := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	b := &image.BuildKit{WorkDir: work, Run: (&fake{}).run, NoPreload: true}
	if _, err := b.BuildImage(context.Background(), serverPlan(), src, "r/x:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(src, "apps", "api", ".ployd")); !os.IsNotExist(err) {
		t.Errorf("preload written with NoPreload: %v", err)
	}
	b2, _ := os.ReadFile(filepath.Join(work, image.PlanFile))
	if bytes.Contains(b2, []byte("NODE_OPTIONS")) {
		t.Errorf("plan %s", b2)
	}
}
