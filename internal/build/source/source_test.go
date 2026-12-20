// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package source_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/source"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
)

func snap(t *testing.T, files map[string]string) *source.Snapshot {
	t.Helper()
	s, err := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, files)))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func monorepo() map[string]string {
	return map[string]string{
		"package.json":                 `{"private":true,"workspaces":["apps/*","packages/*"]}`,
		"package-lock.json":            `{}`,
		"apps/web/package.json":        `{"name":"web","dependencies":{"ui":"*","react":"^19"}}`,
		"apps/web/src/main.ts":         `console.log(1)`,
		"apps/admin/package.json":      `{"name":"admin"}`,
		"packages/ui/package.json":     `{"name":"ui","dependencies":{"tokens":"workspace:*"}}`,
		"packages/ui/button.ts":        `export const b = 1`,
		"packages/tokens/package.json": `{"name":"tokens"}`,
		"packages/tokens/colors.ts":    `export const red = 1`,
		"packages/other/package.json":  `{"name":"other"}`,
		"packages/other/x.ts":          `1`,
		"README.md":                    `hello`,
	}
}

func TestTreeHashSameTreeSameHash(t *testing.T) {
	a, _ := snap(t, monorepo()).TreeHash("apps/web")
	b, _ := snap(t, monorepo()).TreeHash("apps/web")
	if a != b {
		t.Fatal("same tree, different hash")
	}
}

func TestTreeHashFollowsWorkspaceDeps(t *testing.T) {
	base, dirs := snap(t, monorepo()).TreeHash("apps/web")
	if got := strings.Join(dirs, ","); got != "apps/web,packages/tokens,packages/ui" {
		t.Fatalf("dirs = %s", got)
	}
	change := func(path, content string) string {
		f := monorepo()
		f[path] = content
		h, _ := snap(t, f).TreeHash("apps/web")
		return h
	}
	for _, p := range []string{"apps/web/src/main.ts", "packages/ui/button.ts", "packages/tokens/colors.ts", "package-lock.json"} {
		if change(p, "changed") == base {
			t.Errorf("changing %s kept the tree hash", p)
		}
	}
	for _, p := range []string{"packages/other/x.ts", "apps/admin/package.json", "README.md"} {
		if change(p, "changed") != base {
			t.Errorf("changing %s (not a dependency) changed the tree hash", p)
		}
	}
	// At the repo root, everything counts.
	r1, _ := snap(t, monorepo()).TreeHash(".")
	f := monorepo()
	f["README.md"] = "x"
	r2, _ := snap(t, f).TreeHash(".")
	if r1 == r2 {
		t.Error("root project ignores a file")
	}
}

func TestExtract(t *testing.T) {
	dir := t.TempDir()
	tgz := buildtest.TarGz(t, map[string]string{"index.html": "<h1>hi</h1>", "a/b/c.txt": "c", "link": "->a/b/c.txt"})
	if err := source.Extract(bytes.NewReader(tgz), dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "a/b/c.txt"))
	if err != nil || string(b) != "c" {
		t.Fatalf("a/b/c.txt = %q, %v", b, err)
	}
	if l, _ := os.Readlink(filepath.Join(dir, "link")); l != "a/b/c.txt" {
		t.Fatalf("link = %q", l)
	}
}

// The extracted tree is the image's build context and the app runs as
// another user (uid 1000) than the build: every directory, the root
// included, must be searchable by others.
func TestExtractIsReadableByOtherUsers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "src")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tgz := buildtest.TarGz(t, map[string]string{"a/b/c.txt": "c"})
	if err := source.Extract(bytes.NewReader(tgz), dir); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".", "a", "a/b"} {
		fi, err := os.Stat(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o005 != 0o005 {
			t.Errorf("%s is %v: other users cannot enter it", rel, fi.Mode().Perm())
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "a/b/c.txt")); err != nil || fi.Mode().Perm()&0o004 == 0 {
		t.Errorf("a/b/c.txt is not readable by others: %v %v", fi, err)
	}
}

func TestExtractRefusesEscapes(t *testing.T) {
	t.Run("dotdot", func(t *testing.T) {
		tgz := buildtest.TarGz(t, map[string]string{"../evil": "x"})
		if err := source.Extract(bytes.NewReader(tgz), t.TempDir()); err == nil {
			t.Fatal("extracted ../evil")
		}
	})
	t.Run("through a symlink", func(t *testing.T) {
		outside := t.TempDir()
		tgz := buildtest.TarGz(t, map[string]string{"esc": "->" + outside, "esc/pwned": "x"})
		_ = source.Extract(bytes.NewReader(tgz), t.TempDir())
		if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
			t.Fatal("wrote through a symlink out of the directory")
		}
	})
}

func TestGitHubTokenAndFetch(t *testing.T) {
	fake := fakegh.New(fakegh.Options{})
	defer fake.Close()
	repo := fake.AddRepo("acme", "web")
	inst := fake.AddInstallation("acme", repo)
	tgz := buildtest.TarGz(t, map[string]string{"index.html": "x"})
	// The fake has no tarball endpoint; put one in front of it.
	mux := http.NewServeMux()
	var gotAuth string
	mux.HandleFunc("GET /repos/acme/web/tarball/{sha}", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write(tgz)
	})
	proxy, _ := http.NewRequest(http.MethodGet, fake.URL, nil)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		r.URL.Scheme, r.URL.Host = proxy.URL.Scheme, proxy.URL.Host
		r.RequestURI = ""
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	key, err := source.ParsePrivateKey(fake.PrivateKeyPEM())
	if err != nil {
		t.Fatal(err)
	}
	g := &source.GitHub{APIURL: srv.URL, AppID: fake.AppID(), Key: key}
	r := source.Repo{Owner: "acme", Name: "web", InstallationID: inst.ID}
	tok, err := g.Token(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.Value, "ghs_") || tok.ExpiresAt.IsZero() {
		t.Fatalf("token = %+v", tok)
	}
	rc, err := g.Fetch(context.Background(), r, strings.Repeat("a", 40), tok)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if _, err := source.ReadSnapshot(rc); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer "+tok.Value {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if want := srv.URL + "/repos/acme/web/tarball/" + strings.Repeat("a", 40); g.URL(r, strings.Repeat("a", 40)) != want {
		t.Fatalf("URL = %s", g.URL(r, strings.Repeat("a", 40)))
	}
}

// The Snapshot keeps planning files in memory: a repo of many large ones
// is refused rather than held.
func TestReadSnapshotCapsKeptContent(t *testing.T) {
	files := map[string]string{}
	big := strings.Repeat("x", source.MaxKeptFile)
	for i := range source.MaxKeptTotal/source.MaxKeptFile + 2 {
		files[filepath.Join("p", string(rune('a'+i)), "package.json")] = big
	}
	_, err := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, files)))
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v", err)
	}
}

func TestTreeHashWatch(t *testing.T) {
	hash := func(f map[string]string, watch ...string) string {
		h, _ := snap(t, f).TreeHash("apps/web", watch...)
		return h
	}
	changed := monorepo()
	changed["packages/other/x.ts"] = "changed"
	if hash(monorepo()) != hash(changed) {
		t.Fatal("an unwatched package changed the hash")
	}
	for _, g := range []string{"packages/other", "packages/*", "packages/other/**", "/packages/other/x.ts"} {
		if hash(monorepo(), g) == hash(changed, g) {
			t.Errorf("watch %q ignored a change", g)
		}
	}
	if hash(monorepo(), "docs") != hash(changed, "docs") {
		t.Error("watch docs reacted to packages/other")
	}
}

// WP-29: the YAML, template and values files a manifests or helm render
// reads are kept; dependencies and big files are not.
func TestSnapshotKeepsBundleFiles(t *testing.T) {
	s, err := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, map[string]string{
		"k8s/a.yaml": "a: 1", "chart/templates/_helpers.tpl": "x", "values.json": "{}", "src/main.go": "package main",
		"node_modules/x/c.yaml": "c: 1", "k8s/big.yaml": strings.Repeat("a", 300<<10),
	})))
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"k8s/a.yaml": true, "chart/templates/_helpers.tpl": true, "values.json": true,
		"src/main.go": false, "node_modules/x/c.yaml": false, "k8s/big.yaml": false} {
		if _, err := s.Read(p); (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", p, err == nil, want)
		}
	}
}
