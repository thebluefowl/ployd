// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/build/agent"
	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/plan"
)

// The build container asks the helper to fetch; the helper holds the token
// and answers with the step's redacted log.
func TestHelperFetchesForTheBuildContainer(t *testing.T) {
	ws, ctl, secrets := t.TempDir(), t.TempDir(), t.TempDir()
	tgz := filepath.Join(t.TempDir(), "src.tgz")
	if err := os.WriteFile(tgz, buildtest.TarGz(t, map[string]string{"index.html": "hi"}), 0o600); err != nil {
		t.Fatal(err)
	}
	c := agent.Config{Workspace: ws, CtlDir: ctl, HelperDir: t.TempDir(), SecretsDir: secrets, SourceURL: "file://" + tgz,
		Plan: &plan.Plan{Root: ".", Output: "dist"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = agent.RunHelper(ctx, c) }()
	if err := agent.AskHelper(ctx, c, os.Stdout, "fetch"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "src", "index.html")); err != nil || string(b) != "hi" {
		t.Fatalf("source not extracted: %q %v", b, err)
	}
}

// An output directory that is a symlink out of the tree (to the helper's
// own secrets, say) is refused.
func TestHelperRefusesOutputOutsideTheTree(t *testing.T) {
	ws, ctl, outside := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "src", "dist")); err != nil {
		t.Fatal(err)
	}
	c := agent.Config{Workspace: ws, CtlDir: ctl, HelperDir: t.TempDir(), SecretsDir: t.TempDir(),
		Plan: &plan.Plan{Root: ".", Output: "dist"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = agent.RunHelper(ctx, c) }()
	err := agent.AskHelper(ctx, c, os.Stdout, "upload")
	if err == nil || !strings.Contains(err.Error(), "leaves the source tree") {
		t.Fatalf("err = %v", err)
	}
}
