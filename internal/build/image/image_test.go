// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package image_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/image"
	"github.com/thebluefowl/ployd/internal/build/plan"
)

const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func serverPlan() plan.Plan {
	return plan.Plan{Root: "apps/api", Framework: "node", Workload: plan.WorkloadNodeServer, Node: "24",
		Server: &plan.Server{Flavor: "express", Port: 8080, Start: "node server.js", BuildCommand: "npm run compile"}}
}

// fake records every command and plays buildctl's metadata file.
type fake struct {
	cmds    []image.Cmd
	failDbg int
}

func (f *fake) run(_ context.Context, c image.Cmd) error {
	f.cmds = append(f.cmds, c)
	if c.Name == "railpack" {
		for i, a := range c.Args {
			if a == "--plan-out" {
				return os.WriteFile(c.Args[i+1], []byte(`{"deploy":{"startCommand":"node server.js","variables":{"NODE_ENV":"production"}}}`), 0o600)
			}
		}
	}
	if c.Name == "buildctl" && slices.Contains(c.Args, "debug") {
		if f.failDbg > 0 {
			f.failDbg--
			return errors.New("connection refused")
		}
		return nil
	}
	if c.Name == "buildctl" {
		for i, a := range c.Args {
			if a == "--metadata-file" {
				return os.WriteFile(c.Args[i+1], []byte(`{"containerimage.digest":"`+digest+`","image.name":"x"}`), 0o600)
			}
		}
	}
	return nil
}

// WP-13: Railpack plan then buildctl with the Railpack frontend, no
// Dockerfile; build-time secrets only as BuildKit secret mounts.
func TestBuildImageRunsRailpackThenBuildctl(t *testing.T) {
	work := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	secrets := map[string]string{"API_KEY": "s3cr3t-value-1", "DATABASE_URL": "postgres://u:hunter2@db/x"}
	f := &fake{failDbg: 2}
	b := &image.BuildKit{Secrets: secrets, CacheKey: "prj_1", Insecure: true, WorkDir: work,
		BaseEnv: []string{"PATH=/usr/bin", "HOME=/workspace/home"}, Run: f.run}
	got, err := b.BuildImage(context.Background(), serverPlan(), src, "ployd-registry.ployd-system:5000/acme/api:rel_1")
	if err != nil {
		t.Fatal(err)
	}
	if got != digest {
		t.Fatalf("digest %q", got)
	}
	if len(f.cmds) != 5 || f.cmds[0].Name != "railpack" || f.cmds[4].Name != "buildctl" {
		t.Fatalf("commands %+v", f.cmds)
	}
	prep, build := f.cmds[0], f.cmds[4]
	ctxDir := filepath.Join(src, "apps", "api")
	wantPrep := []string{"prepare", ctxDir, "--plan-out", filepath.Join(work, image.PlanFile), "--info-out",
		filepath.Join(work, image.InfoFile), "--error-missing-start", "--build-cmd", "npm run compile",
		"--start-cmd", "node server.js", "--env", "API_KEY", "--env", "DATABASE_URL", "--env", "RAILPACK_NODE_VERSION"}
	if !slices.Equal(prep.Args, wantPrep) {
		t.Fatalf("prepare args\n got %q\nwant %q", prep.Args, wantPrep)
	}
	for _, want := range [][]string{
		{"--frontend", "gateway.v0"},
		{"--opt", "source=" + image.DefaultFrontend},
		{"--local", "context=" + ctxDir},
		{"--local", "dockerfile=" + work},
		{"--opt", "filename=railpack-plan.json"},
		{"--output", "type=image,name=ployd-registry.ployd-system:5000/acme/api:rel_1,push=true,oci-mediatypes=true,compression=zstd,registry.insecure=true"},
		{"--opt", "build-arg:cache-key=prj_1"},
		{"--secret", "id=API_KEY,env=API_KEY"},
		{"--secret", "id=DATABASE_URL,env=DATABASE_URL"},
		{"--secret", "id=RAILPACK_NODE_VERSION,env=RAILPACK_NODE_VERSION"},
		{"--addr", image.DefaultAddr},
	} {
		if !containsSeq(build.Args, want) {
			t.Errorf("buildctl args lack %q:\n%q", want, build.Args)
		}
	}
	// The values are only in the two processes' environments.
	for _, c := range f.cmds {
		joined := strings.Join(c.Args, " ")
		for _, v := range secrets {
			if strings.Contains(joined, v) {
				t.Errorf("%s args carry a secret value: %q", c.Name, c.Args)
			}
		}
		if strings.Contains(joined, "Dockerfile") {
			t.Errorf("%s args name a Dockerfile: %q", c.Name, c.Args)
		}
	}
	for _, c := range []image.Cmd{prep, build} {
		if !slices.Contains(c.Env, "API_KEY=s3cr3t-value-1") || !slices.Contains(c.Env, "PATH=/usr/bin") ||
			!slices.Contains(c.Env, "RAILPACK_NODE_VERSION=24") {
			t.Errorf("%s env %q", c.Name, c.Env)
		}
	}
}

// A changed secret value changes the secrets hash (cache invalidation)
// though the value never appears.
func TestSecretsHash(t *testing.T) {
	a := image.SecretsHash(map[string]string{"A": "1"})
	if a == image.SecretsHash(map[string]string{"A": "2"}) || a != image.SecretsHash(map[string]string{"A": "1"}) {
		t.Fatal("hash not value-sensitive or not stable")
	}
	if len(a) != 64 {
		t.Fatal(a)
	}
}

func TestBuildImageRefusals(t *testing.T) {
	f := &fake{}
	b := &image.BuildKit{WorkDir: t.TempDir(), Run: f.run}
	if _, err := b.BuildImage(context.Background(), plan.Plan{Workload: plan.WorkloadSPA}, "/src", "r:t"); err == nil {
		t.Error("built an SPA")
	}
	b.Secrets = map[string]string{"BAD NAME": "x"}
	if _, err := b.BuildImage(context.Background(), serverPlan(), "/src", "r:t"); err == nil {
		t.Error("accepted an env name that cannot be a secret id")
	}
	if len(f.cmds) != 0 {
		t.Fatalf("ran %+v", f.cmds)
	}
}

func TestReadDigest(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.json")
	_ = os.WriteFile(p, []byte(`{"containerimage.digest":"sha256:short"}`), 0o600)
	if _, err := image.ReadDigest(p); err == nil {
		t.Fatal("accepted a bad digest")
	}
	if image.ValidDigest("sha256:abc") || !image.ValidDigest(digest) {
		t.Fatal("ValidDigest")
	}
}

func containsSeq(xs, seq []string) bool {
	for i := 0; i+len(seq) <= len(xs); i++ {
		if slices.Equal(xs[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}
