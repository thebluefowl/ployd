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
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/agent"
	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/image"
)

// WP-15: a Next.js server is built from a generated Dockerfile (here
// played by a recorder): the app's config is wrapped to force a
// standalone build in the pod's copy only, the assets target is exported
// and uploaded with ployd-sync, the runtime target is pushed, and the
// result names the static manifest and public/'s paths.
func TestAgentBuildsNextStandalone(t *testing.T) {
	tgz := buildtest.TarGz(t, map[string]string{
		"package.json":      `{"scripts":{"build":"next build"},"dependencies":{"next":"14.2.35","react":"18","react-dom":"18"}}`,
		"package-lock.json": `{}`,
		"next.config.js":    "module.exports = { reactStrictMode: true };\n",
		"app/page.tsx":      "export default function P() { return null }\n",
		"public/robots.txt": "User-agent: *\n",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	defer srv.Close()
	const digest = "sha256:cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
	work := t.TempDir()
	ws := filepath.Join(work, "ws")
	var cmds []image.Cmd
	var wrapper, userCfg []byte
	run := func(_ context.Context, c image.Cmd) error {
		cmds = append(cmds, c)
		_, _ = fmt.Fprintf(c.Out, "%s %s\n", c.Name, strings.Join(c.Args, " "))
		args := strings.Join(c.Args, " ")
		switch {
		case strings.Contains(args, "target=assets"):
			wrapper, _ = os.ReadFile(filepath.Join(ws, "src", "next.config.js"))
			userCfg, _ = os.ReadFile(filepath.Join(ws, "src", "next.config.ployd-user.js"))
			dest := filepath.Join(ws, "static")
			for p, v := range map[string]string{"_next/static/abc/_buildManifest.js": "x", "_next/static/chunks/1.js": "y",
				"robots.txt": "User-agent: *\n", "img/logo.svg": "<svg/>"} {
				_ = os.MkdirAll(filepath.Dir(filepath.Join(dest, p)), 0o755)
				if err := os.WriteFile(filepath.Join(dest, p), []byte(v), 0o600); err != nil {
					return err
				}
			}
		case strings.Contains(args, "target=runtime"):
			for i, a := range c.Args {
				if a == "--metadata-file" {
					return os.WriteFile(c.Args[i+1], []byte(`{"containerimage.digest":"`+digest+`"}`), 0o600)
				}
			}
		}
		return nil
	}
	syncOut := filepath.Join(work, "sync")
	bin := filepath.Join(work, "ployd-sync")
	if err := os.WriteFile(bin, []byte(strings.ReplaceAll(fakeSync, "__OUT__", syncOut)), 0o755); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	result := filepath.Join(work, "termination-log")
	var log bytes.Buffer
	err := agent.Run(context.Background(), agent.Config{ReleaseID: releaseID, SourceURL: srv.URL, Workspace: ws,
		CacheDir: filepath.Join(work, "c"), SecretsDir: secrets(t, map[string]string{"NEXT_SECRET": "very-secret-next-value"}),
		Out: &log, ImageRef: "ployd-registry.ployd-system:5000/acme/web:" + releaseID, RegistryInsecure: true,
		ResultFile: result, ImageRun: run, SyncBin: bin, S3Endpoint: "http://s3.test:8333"})
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	raw, _ := os.ReadFile(result)
	var res agent.Result
	if json.Unmarshal(raw, &res) != nil || res.ImageDigest != digest || !res.StaticManifest ||
		!slices.Equal(res.StaticPaths, []string{"/img/logo.svg", "/robots.txt"}) {
		t.Fatalf("result %s", raw)
	}
	if !strings.Contains(string(wrapper), `require("./next.config.ployd-user.js")`) || !strings.Contains(string(wrapper), `output: "standalone"`) ||
		string(userCfg) != "module.exports = { reactStrictMode: true };\n" {
		t.Fatalf("wrapper:\n%s\nuser:\n%s", wrapper, userCfg)
	}
	var targets []string
	for _, c := range cmds {
		if strings.Contains(strings.Join(c.Args, " "), "very-secret-next-value") {
			t.Errorf("secret value in %s args", c.Name)
		}
		for _, a := range c.Args {
			if strings.HasPrefix(a, "target=") {
				targets = append(targets, a)
			}
		}
	}
	if !slices.Equal(targets, []string{"target=assets", "target=runtime"}) {
		t.Fatalf("targets %v", targets)
	}
	df, err := os.ReadFile(filepath.Join(ws, "next-image", image.NextDockerfileName))
	if err != nil || !strings.Contains(string(df), "FROM docker.io/library/node:24-bookworm-slim AS build") ||
		!strings.Contains(string(df), "--mount=type=secret,id=NEXT_SECRET,env=NEXT_SECRET") {
		t.Fatalf("Dockerfile (%v):\n%s", err, df)
	}
	// ployd-sync uploaded the assets with no SPA fallback.
	args, _ := os.ReadFile(filepath.Join(syncOut, "args"))
	if !strings.Contains(string(args), filepath.Join(ws, "static")) {
		t.Fatalf("sync args %s", args)
	}
	if _, err := os.Stat(filepath.Join(syncOut, "files", "_next", "static", "chunks", "1.js")); err != nil {
		t.Fatalf("uploaded files: %v", err)
	}
	cfg, _ := os.ReadFile(filepath.Join(ws, "sync-config.json"))
	if !strings.Contains(string(cfg), `"fallback":null`) || !strings.Contains(string(cfg), "immutable") {
		t.Fatalf("sync config %s", cfg)
	}
	if out := log.String(); strings.Contains(out, "very-secret-next-value") || !strings.Contains(out, "standalone") {
		t.Fatalf("log:\n%s", out)
	}
}

func TestStaticPathsCap(t *testing.T) {
	dir := t.TempDir()
	write := func(p string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, p), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("_next/static/a.js")
	write("favicon.ico")
	write("a b.txt") // a space: no Gateway match, the app serves it
	for i := range 100 {
		write(fmt.Sprintf("deep/dir/f%03d.png", i))
	}
	all, err := agent.StaticPaths(dir)
	if err != nil || len(all) != 102 || all[0] != "/a b.txt" {
		t.Fatalf("paths %d %v", len(all), err)
	}
	res := agent.Result{StaticPaths: agent.CapPaths(all)}
	if len(res.StaticPaths) != agent.MaxStaticPaths || !slices.Contains(res.StaticPaths, "/favicon.ico") ||
		slices.Contains(res.StaticPaths, "/a b.txt") {
		t.Fatalf("capped %d %v", len(res.StaticPaths), res.StaticPaths[:3])
	}
	b, _ := json.Marshal(agent.Result{ImageDigest: "sha256:" + strings.Repeat("a", 64), StaticManifest: true, StaticPaths: res.StaticPaths})
	if len(b) > 4096 {
		t.Fatalf("result is %d bytes, over the termination message", len(b))
	}
}
