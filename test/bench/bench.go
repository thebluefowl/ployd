// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package bench is the build-speed benchmark (WP-11): it measures push
// received → traffic switched on a running Ployd for four cases per
// fixture and reports p50/p95. This file holds what needs no cluster (the
// fixtures' changes, the statistics, the report, the gate); the run itself
// is live_test.go, behind the bench build tag:
//
//	go test -tags bench -count=1 -timeout 3h -v ./test/bench/
package bench

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/thebluefowl/ployd/test/fixtures"
	"github.com/thebluefowl/ployd/test/fixtures/gen"
)

// Case is one kind of push the benchmark times.
type Case string

// The four cases of the Phase 1 gate.
const (
	// Identical pushes a commit whose tree equals the deployed one.
	Identical Case = "identical-tree"
	// Source changes one source file (the marker).
	Source Case = "source-change"
	// Lockfile changes the lockfile (and the marker, to see the switch).
	Lockfile Case = "lockfile-change"
	// Cold commits a source change and builds it without any cache
	// (POST /projects/{id}/builds with skipCache).
	Cold Case = "cold-build"
)

// Cases are every case, in the order a run takes them.
var Cases = []Case{Identical, Source, Lockfile, Cold}

// Fixture is a benchmark fixture: test/fixtures/<Name>, served by the
// fake GitHub as acme/<Name>.
type Fixture struct {
	Name string
	// MarkerFile holds the marker; Marker writes its content for a token.
	MarkerFile string
	Marker     func(token string) string
	// Lockfile is package-lock.json or pnpm-lock.yaml; PackageJSON is the
	// package.json whose version a JSON lockfile carries.
	Lockfile, PackageJSON string
	// ProbePath answers with the marker once the release serves: in the
	// body, or (an SPA) in a JS asset the page references.
	ProbePath string
	// Generate adds files that are not committed (vite-react-50k).
	Generate func() map[string][]byte
}

func jsMarker(name string) func(string) string {
	return func(token string) string {
		return "// SPDX-License-Identifier: AGPL-3.0-only\n// The benchmark rewrites this line to check that a new release serves.\n" +
			fmt.Sprintf("export const marker = %q;\n", name+" marker "+token)
	}
}

func tsMarker(name string) func(string) string {
	return func(token string) string {
		return "// SPDX-License-Identifier: AGPL-3.0-only\n// Copyright (C) 2026 The Ployd Authors\n\n// The benchmark rewrites this line to check that a new release serves.\n" +
			fmt.Sprintf("export const marker = %q;\n", name+" marker "+token)
	}
}

// Fixtures are the five benchmark fixtures. ViteGate is the one the gate
// reads.
func Fixtures() []Fixture {
	return []Fixture{
		{Name: "vite-react-50k", MarkerFile: "src/marker.js", Marker: jsMarker("vite-react-50k"),
			Lockfile: "package-lock.json", PackageJSON: "package.json", ProbePath: "/",
			Generate: func() map[string][]byte { return gen.ViteReact(gen.ViteReact50kLines) }},
		{Name: "next-standalone", MarkerFile: "lib/marker.ts", Marker: tsMarker("next-standalone"),
			Lockfile: "package-lock.json", PackageJSON: "package.json", ProbePath: "/api/hello"},
		{Name: "nestjs", MarkerFile: "src/marker.ts", Marker: tsMarker("nestjs"),
			Lockfile: "package-lock.json", PackageJSON: "package.json", ProbePath: "/"},
		{Name: "pnpm-monorepo", MarkerFile: "packages/ui/src/marker.js", Marker: jsMarker("pnpm-monorepo"),
			Lockfile: "pnpm-lock.yaml", ProbePath: "/"},
		{Name: "next-finmo-shape", MarkerFile: "lib/marker.ts", Marker: tsMarker("next-finmo-shape"),
			Lockfile: "package-lock.json", PackageJSON: "package.json", ProbePath: "/api/health"},
	}
}

// GateFixture and GateCase are what the gate holds to GateLimit.
const (
	GateFixture = "vite-react-50k"
	GateCase    = Source
)

// Tree is the fixture's whole repository: its committed files plus the
// generated ones.
func Tree(f Fixture) (map[string][]byte, error) {
	files := map[string][]byte{}
	fsys := fixtures.Bench(f.Name)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		files[p] = b
		return err
	})
	if err != nil {
		return nil, err
	}
	if f.Generate != nil {
		for p, b := range f.Generate() {
			files[p] = b
		}
	}
	if _, ok := files[f.MarkerFile]; !ok {
		return nil, fmt.Errorf("%s: no marker file %s", f.Name, f.MarkerFile)
	}
	return files, nil
}

// Changes are the files a case commits on top of tree (which it updates):
// the marker with token for every case but Identical, which rewrites the
// marker with its current bytes so the tree stays the same; Lockfile also
// rewrites the lockfile (n makes each run's lockfile different).
func Changes(f Fixture, c Case, tree map[string][]byte, token string, n int) (map[string][]byte, error) {
	ch := map[string][]byte{}
	switch c {
	case Identical:
		ch[f.MarkerFile] = tree[f.MarkerFile]
	case Source, Cold:
		ch[f.MarkerFile] = []byte(f.Marker(token))
	case Lockfile:
		ch[f.MarkerFile] = []byte(f.Marker(token))
		lock, pkg, err := BumpLockfile(f, tree, n)
		if err != nil {
			return nil, err
		}
		ch[f.Lockfile] = lock
		if pkg != nil {
			ch[f.PackageJSON] = pkg
		}
	default:
		return nil, fmt.Errorf("unknown case %q", c)
	}
	for p, b := range ch {
		tree[p] = b
	}
	return ch, nil
}

var versionRE = regexp.MustCompile(`"version": "[^"]*"`)

// BumpLockfile changes the lockfile's bytes without changing what it
// installs, so a frozen install still passes while every dependency cache
// keyed on the lockfile misses. A JSON lockfile gets the root package's
// version 0.1.<n> (in package-lock.json's top level and packages[""], and in
// package.json, which npm ci compares); pnpm-lock.yaml gets a comment.
func BumpLockfile(f Fixture, tree map[string][]byte, n int) (lock, pkg []byte, err error) {
	old, ok := tree[f.Lockfile]
	if !ok {
		return nil, nil, fmt.Errorf("%s: no %s", f.Name, f.Lockfile)
	}
	if strings.HasSuffix(f.Lockfile, ".yaml") {
		body := regexp.MustCompile(`(?m)^# ployd-bench .*\n`).ReplaceAll(old, nil)
		return append([]byte(fmt.Sprintf("# ployd-bench lockfile change %d\n", n)), body...), nil, nil
	}
	v := fmt.Sprintf(`"version": "0.1.%d"`, n)
	lock, k := replaceFirst(old, v, 2)
	if k != 2 {
		return nil, nil, fmt.Errorf("%s: %s has %d root version fields, want 2", f.Name, f.Lockfile, k)
	}
	pkg, k = replaceFirst(tree[f.PackageJSON], v, 1)
	if k != 1 {
		return nil, nil, fmt.Errorf("%s: %s has no version", f.Name, f.PackageJSON)
	}
	return lock, pkg, nil
}

// replaceFirst replaces the first n "version" fields; it returns how many
// it replaced.
func replaceFirst(b []byte, repl string, n int) ([]byte, int) {
	done := 0
	out := versionRE.ReplaceAllFunc(b, func(m []byte) []byte {
		if done == n {
			return m
		}
		done++
		return []byte(repl)
	})
	return out, done
}

var assetRE = regexp.MustCompile(`(?:src|href)="(/assets/[^"]+\.js)"`)

// AssetRefs are the JS assets an HTML page references, at most four.
func AssetRefs(html string) []string {
	var out []string
	for _, m := range assetRE.FindAllStringSubmatch(html, -1) {
		out = append(out, m[1])
		if len(out) == 4 {
			break
		}
	}
	return out
}

// Fetch gets a path from the deployed app: status and body.
type Fetch func(path string) (int, string, error)

// Serves reports whether path answers 200 with token in its body or in a JS
// asset it references.
func Serves(fetch Fetch, path, token string) (bool, error) {
	code, body, err := fetch(path)
	if err != nil {
		return false, err
	}
	if code != 200 {
		return false, fmt.Errorf("%s: %d", path, code)
	}
	if strings.Contains(body, token) {
		return true, nil
	}
	for _, a := range AssetRefs(body) {
		code, js, err := fetch(a)
		if err != nil {
			return false, err
		}
		if code == 200 && strings.Contains(js, token) {
			return true, nil
		}
	}
	return false, nil
}
