// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/agent"
	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/image"
	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/source"
)

const releaseID = "rel_01jx0000000000000000000000"

// fakeSync stands in for ployd-sync when no real one and no S3 are given:
// it records its arguments and environment and copies the output.
const fakeSync = `#!/bin/sh
set -eu
out="__OUT__"
mkdir -p "$out/files"
printf '%s\n' "$@" > "$out/args"
env > "$out/env"
while [ $# -gt 0 ]; do
  case "$1" in
    --dir) cp -R "$2/." "$out/files/"; shift 2 ;;
    *) shift ;;
  esac
done
echo '{"uploaded":1}'
`

// secrets writes the per-build Secret's files as the pod mounts them.
func secrets(t *testing.T, env map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	write := func(p, v string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(v), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	write("source/token", "ghs_agenttoken")
	write("s3/access-key-id", os.Getenv("AWS_ACCESS_KEY_ID"))
	write("s3/secret-access-key", firstNonEmpty(os.Getenv("AWS_SECRET_ACCESS_KEY"), "s3-secret-for-test"))
	for k, v := range env {
		write("env/"+k, v)
	}
	return dir
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// The in-pod driver end to end, in-process: fetch the fixture's tarball
// over HTTP with the token, detect, npm ci, build, then ployd-sync (the real
// binary and S3 when PLOYD_TEST_SYNC_BIN and PLOYD_TEST_S3_ENDPOINT are
// set, else a recording stand-in). The build-time secret reaches the build
// but not the log.
func TestAgentBuildsFixture(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm is not installed")
	}
	tgz := buildtest.TarGz(t, buildtest.Files(t, "../testdata/spa"))
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write(tgz)
	}))
	defer srv.Close()

	snap, err := source.ReadSnapshot(bytes.NewReader(tgz))
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Resolve(snap, plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Install != "npm ci" || p.Build != "npm run build" || p.Output != "dist" {
		t.Fatalf("plan %+v", p)
	}

	work := t.TempDir()
	syncOut := filepath.Join(work, "synced")
	cfg := agent.Config{
		BuildID: "bld_01jx0000000000000000000000", ReleaseID: releaseID, SourceURL: srv.URL + "/repos/acme/web/tarball/x",
		Plan: &p, Workspace: filepath.Join(work, "ws"), CacheDir: filepath.Join(work, "cache"),
		SecretsDir: secrets(t, map[string]string{"FIXTURE_SECRET": "very-secret-build-value"}),
		S3Bucket:   firstNonEmpty(os.Getenv("PLOYD_TEST_S3_BUCKET"), "ployd-sync-test"), S3Region: "us-east-1",
	}
	realSync := os.Getenv("PLOYD_TEST_SYNC_BIN") != "" && os.Getenv("PLOYD_TEST_S3_ENDPOINT") != ""
	if realSync {
		cfg.SyncBin, cfg.S3Endpoint = os.Getenv("PLOYD_TEST_SYNC_BIN"), os.Getenv("PLOYD_TEST_S3_ENDPOINT")
	} else {
		bin := filepath.Join(work, "ployd-sync")
		if err := os.WriteFile(bin, []byte(strings.ReplaceAll(fakeSync, "__OUT__", syncOut)), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.SyncBin, cfg.S3Endpoint = bin, "http://s3.test:8333"
	}
	var log bytes.Buffer
	cfg.Out = &log
	if err := agent.Run(context.Background(), cfg); err != nil {
		t.Fatalf("build failed: %v\n%s", err, log.String())
	}
	out := log.String()
	if auth != "Bearer ghs_agenttoken" {
		t.Errorf("tarball Authorization = %q", auth)
	}
	if strings.Contains(out, "very-secret-build-value") || !strings.Contains(out, "secret is ********") {
		t.Fatalf("build-time secret not masked:\n%s", out)
	}
	if strings.Contains(out, "ghs_agenttoken") || strings.Contains(out, "s3-secret-for-test") {
		t.Fatalf("token in the log:\n%s", out)
	}
	asset := regexp.MustCompile(`assets/main-[0-9a-f]{8}\.js`).FindString(out)
	if asset == "" {
		t.Fatalf("no hashed asset in log:\n%s", out)
	}

	if realSync {
		s3 := &objstore.S3{Endpoint: cfg.S3Endpoint, Bucket: cfg.S3Bucket, Region: "us-east-1",
			AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY")}
		m, err := s3.Get(context.Background(), "manifests/"+releaseID+".json")
		if err != nil {
			t.Fatal(err)
		}
		var man struct {
			Files   map[string]any   `json:"files"`
			Headers []map[string]any `json:"headers"`
		}
		if err := json.Unmarshal(m, &man); err != nil {
			t.Fatal(err)
		}
		if man.Files["/index.html"] == nil || man.Files["/"+asset] == nil || len(man.Headers) != 1 {
			t.Fatalf("manifest %s", m)
		}
		return
	}
	b, err := os.ReadFile(filepath.Join(syncOut, "files", "index.html"))
	if err != nil || !strings.Contains(string(b), asset) {
		t.Fatalf("synced index.html %q %v", b, err)
	}
	args, _ := os.ReadFile(filepath.Join(syncOut, "args"))
	for _, want := range []string{"--release\n" + releaseID, "--endpoint\nhttp://s3.test:8333", "--bucket\n"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("ployd-sync args missing %q:\n%s", want, args)
		}
	}
	var sc map[string]any
	cfgPath := filepath.Join(cfg.Workspace, "sync-config.json")
	raw, _ := os.ReadFile(cfgPath)
	if json.Unmarshal(raw, &sc) != nil || sc["headers"] == nil {
		t.Errorf("sync config %s", raw)
	}
	env, _ := os.ReadFile(filepath.Join(syncOut, "env"))
	if strings.Contains(string(env), "FIXTURE_SECRET") || !strings.Contains(string(env), "AWS_SECRET_ACCESS_KEY=") {
		t.Errorf("ployd-sync environment:\n%s", env)
	}
	if _, err := os.Stat(filepath.Join(cfg.CacheDir, "npm")); err != nil {
		t.Errorf("npm cache not on the cache volume: %v", err)
	}
}

// WP-13: a node-server build runs railpack prepare then buildctl (here
// played by a recorder), reports the digest in the result file, and the
// build-time secret is only in the commands' environment, never an
// argument or the log.
func TestAgentBuildsServerImage(t *testing.T) {
	tgz := buildtest.TarGz(t, map[string]string{
		"package.json":      `{"scripts":{"start":"node server.js"},"dependencies":{"express":"^5"}}`,
		"package-lock.json": `{}`,
		"server.js":         "require('express')().listen(process.env.PORT)",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	defer srv.Close()
	const digest = "sha256:abababababababababababababababababababababababababababababababab"
	var cmds []image.Cmd
	run := func(_ context.Context, c image.Cmd) error {
		cmds = append(cmds, c)
		_, _ = fmt.Fprintf(c.Out, "%s %s\n", c.Name, strings.Join(c.Args, " "))
		_, _ = fmt.Fprintln(c.Out, "echo very-secret-build-value")
		for i, a := range c.Args {
			if a == "--metadata-file" {
				return os.WriteFile(c.Args[i+1], []byte(`{"containerimage.digest":"`+digest+`"}`), 0o600)
			}
			if a == "--plan-out" { // railpack prepare's plan (the preload is added to it)
				return os.WriteFile(c.Args[i+1], []byte(`{"deploy":{}}`), 0o600)
			}
		}
		return nil
	}
	work := t.TempDir()
	result := filepath.Join(work, "termination-log")
	var log bytes.Buffer
	err := agent.Run(context.Background(), agent.Config{ReleaseID: releaseID, SourceURL: srv.URL, Workspace: filepath.Join(work, "ws"),
		CacheDir: filepath.Join(work, "c"), SecretsDir: secrets(t, map[string]string{"FIXTURE_SECRET": "very-secret-build-value"}),
		Out: &log, ImageRef: "ployd-registry.ployd-system:5000/acme/api:" + releaseID, RegistryInsecure: true,
		ResultFile: result, ImageRun: run})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	raw, _ := os.ReadFile(result)
	var res agent.Result
	if json.Unmarshal(raw, &res) != nil || res.ImageDigest != digest {
		t.Fatalf("result %s", raw)
	}
	if len(cmds) < 3 || cmds[0].Name != "railpack" || cmds[len(cmds)-1].Name != "buildctl" {
		t.Fatalf("commands %+v", cmds)
	}
	for _, c := range cmds {
		if strings.Contains(strings.Join(c.Args, " "), "very-secret-build-value") {
			t.Errorf("secret value in %s args", c.Name)
		}
	}
	last := cmds[len(cmds)-1]
	if !slices.Contains(last.Env, "FIXTURE_SECRET=very-secret-build-value") ||
		!slices.Contains(last.Args, "id=FIXTURE_SECRET,env=FIXTURE_SECRET") {
		t.Errorf("buildctl env %q args %q", last.Env, last.Args)
	}
	out := log.String()
	if strings.Contains(out, "very-secret-build-value") || !strings.Contains(out, digest) || !strings.Contains(out, "express") {
		t.Fatalf("log:\n%s", out)
	}
}

func TestAgentServerBuildNeedsImageRef(t *testing.T) {
	tgz := buildtest.TarGz(t, map[string]string{"package.json": `{"dependencies":{"next":"15"}}`})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	defer srv.Close()
	work := t.TempDir()
	err := agent.Run(context.Background(), agent.Config{ReleaseID: releaseID, SourceURL: srv.URL, Workspace: work,
		CacheDir: filepath.Join(work, "c"), SecretsDir: filepath.Join(work, "s"), Out: &bytes.Buffer{}})
	if err == nil || !strings.Contains(err.Error(), "PLOYD_IMAGE_REF") {
		t.Fatalf("err = %v", err)
	}
}

func TestAgentFailedBuild(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm is not installed")
	}
	tgz := buildtest.TarGz(t, map[string]string{
		"package.json": `{"name":"x","version":"0.0.0","scripts":{"build":"node -e \"process.exit(3)\""}}`,
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	defer srv.Close()
	work := t.TempDir()
	err := agent.Run(context.Background(), agent.Config{ReleaseID: releaseID, SourceURL: srv.URL, Workspace: work,
		CacheDir: filepath.Join(work, "c"), SecretsDir: filepath.Join(work, "s"), Out: &bytes.Buffer{}})
	if err == nil || !strings.Contains(err.Error(), "build failed") {
		t.Fatalf("err = %v", err)
	}
}
