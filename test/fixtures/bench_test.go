// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package fixtures_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/test/fixtures"
	"github.com/thebluefowl/ployd/test/fixtures/gen"
)

func walk(t *testing.T, fsys fs.FS) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		out[p] = b
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func validatePloydToml(t *testing.T, src []byte) map[string]any {
	t.Helper()
	b, err := contracts.FS.ReadFile(contracts.PloydSchema)
	if err != nil {
		t.Fatal(err)
	}
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(contracts.PloydSchema, schemaDoc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(contracts.PloydSchema)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if _, err := toml.Decode(string(src), &v); err != nil {
		t.Fatal(err)
	}
	j, _ := json.Marshal(v)
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(j))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(doc); err != nil {
		t.Error(err)
	}
	return v
}

// Every benchmark fixture is a repository with a build script, a committed
// lockfile and a valid ployd.toml, and nothing installed or built.
func TestBenchFixtures(t *testing.T) {
	// vite-spa, express-app (WP-13), next-isr (WP-15), sqlite-app (WP-21), worker-app, image-app, stateful-app, sidecar-app, manifests-app and helm-app (WP-29) and the benchmark fixtures.
	if len(fixtures.Repos()) != 10+len(fixtures.BenchFixtures) {
		t.Errorf("Repos() has %d repositories", len(fixtures.Repos()))
	}
	for _, name := range fixtures.BenchFixtures {
		t.Run(name, func(t *testing.T) {
			files := walk(t, fixtures.Bench(name))
			for p := range files {
				if strings.Contains("/"+p, "/node_modules/") || strings.HasPrefix(p, ".next/") || strings.HasPrefix(p, "dist/") {
					t.Errorf("embedded %s", p)
				}
			}
			var pkg struct {
				Scripts map[string]string `json:"scripts"`
			}
			if err := json.Unmarshal(files["package.json"], &pkg); err != nil {
				t.Fatal(err)
			}
			if pkg.Scripts["build"] == "" {
				t.Error("no build script")
			}
			if files["package-lock.json"] == nil && files["pnpm-lock.yaml"] == nil {
				t.Error("no lockfile")
			}
			if files["ployd.toml"] == nil {
				t.Fatal("no ployd.toml")
			}
			validatePloydToml(t, files["ployd.toml"])
		})
	}
}

// The committed generated files of next-app-shape are what
// test/fixtures/gen writes (go run ./test/fixtures/gen/fixturegen
// -fixture next-app-shape), on disk and embedded.
func TestNextAppShapeGeneratedIsCurrent(t *testing.T) {
	embedded := walk(t, fixtures.Bench("next-app-shape"))
	for p, want := range gen.NextApp() {
		disk, err := os.ReadFile(filepath.Join("next-app-shape", filepath.FromSlash(p)))
		if err != nil || !bytes.Equal(disk, want) {
			t.Errorf("%s is stale on disk (%v): run go run ./test/fixtures/gen/fixturegen -fixture next-app-shape", p, err)
		}
		if !bytes.Equal(embedded[p], want) {
			t.Errorf("%s is not embedded as generated", p)
		}
	}
	// Nothing generated is left over from an older generator.
	for p := range embedded {
		if strings.HasSuffix(p, "/route.ts") || strings.HasPrefix(p, "app/sections/") {
			if _, ok := gen.NextApp()[p]; !ok {
				t.Errorf("%s is not generated any more: delete it", p)
			}
		}
	}
}

// The vendored @ployd/functions is the built packages/functions (checked
// when it has been built: pnpm --filter @ployd/functions build; CI's
// e2e-phase1 job builds it and checks this).
func TestNextAppVendoredFunctionsIsCurrent(t *testing.T) {
	pkgDir := filepath.Join("..", "..", "packages", "functions")
	if _, err := os.Stat(filepath.Join(pkgDir, "dist")); err != nil {
		if os.Getenv("PLOYD_REQUIRE_FUNCTIONS_DIST") == "1" {
			t.Fatalf("packages/functions is not built: %v", err)
		}
		t.Skip("packages/functions is not built (pnpm --filter @ployd/functions build)")
	}
	want, err := gen.FunctionsVendor(pkgDir)
	if err != nil {
		t.Fatal(err)
	}
	embedded := walk(t, fixtures.Bench("next-app-shape"))
	for p, b := range want {
		if !bytes.Equal(embedded[p], b) {
			t.Errorf("%s is stale: run pnpm --filter @ployd/functions build && go run ./test/fixtures/gen/fixturegen -fixture next-app-shape", p)
		}
	}
	for p := range embedded {
		if strings.HasPrefix(p, gen.FunctionsVendorDir+"/") && want[p] == nil {
			t.Errorf("%s is no longer published by packages/functions: regenerate", p)
		}
	}
}

var envRefRE = regexp.MustCompile(`process\.env\.([A-Z0-9_]+)`)

// next-app-shape has the shape WP-15/16/19a/26 build on.
func TestNextAppShape(t *testing.T) {
	files := walk(t, fixtures.Bench("next-app-shape"))

	var routes, waitUntil, ployd, crons []string
	for p, b := range files {
		if !strings.HasSuffix(p, "/route.ts") {
			continue
		}
		routes = append(routes, p)
		s := string(b)
		if !strings.Contains(s, `export const dynamic = "force-dynamic";`) {
			t.Errorf("%s is not force-dynamic", p)
		}
		for _, pkg := range []string{gen.VercelFunctions, gen.PloydFunctions} {
			if strings.Contains(s, `from "`+pkg+`"`) {
				if !strings.Contains(s, "waitUntil(") {
					t.Errorf("%s imports %s without waitUntil", p, pkg)
				}
				waitUntil = append(waitUntil, p)
				if pkg == gen.PloydFunctions {
					ployd = append(ployd, p)
				}
			}
		}
		if strings.HasPrefix(p, "app/api/cron/") {
			if !strings.Contains(s, "checkCron(req)") {
				t.Errorf("%s does not check CRON_SECRET", p)
			}
			crons = append(crons, "/"+strings.TrimSuffix(strings.TrimPrefix(p, "app/"), "/route.ts"))
		}
	}
	if len(routes) != gen.NextAppRouteCount {
		t.Errorf("%d route handlers, want %d", len(routes), gen.NextAppRouteCount)
	}
	if len(waitUntil) != 5 || len(ployd) != 1 {
		t.Errorf("%d waitUntil routes (%d from @ployd/functions), want 5 (4 + 1): %v", len(waitUntil), len(ployd), waitUntil)
	}
	if !strings.Contains(string(files["lib/cron.ts"]), "Bearer ${secret}") {
		t.Error("lib/cron.ts does not compare the Bearer CRON_SECRET header")
	}

	// vercel.json: ten crons, each a route, and ployd.toml's jobs the same.
	var vj struct {
		Crons []struct{ Path, Schedule string } `json:"crons"`
	}
	if err := json.Unmarshal(files["vercel.json"], &vj); err != nil {
		t.Fatal(err)
	}
	if len(vj.Crons) != 10 {
		t.Errorf("%d crons, want 10", len(vj.Crons))
	}
	sort.Strings(crons)
	var vpaths []string
	five := 0
	for _, c := range vj.Crons {
		vpaths = append(vpaths, c.Path)
		if strings.HasPrefix(c.Schedule, "*/5 ") {
			five++
		}
	}
	sort.Strings(vpaths)
	if strings.Join(crons, ",") != strings.Join(vpaths, ",") {
		t.Errorf("cron routes %v, vercel.json %v", crons, vpaths)
	}
	if five < 2 {
		t.Errorf("%d five-minute crons, want at least 2", five)
	}
	toml := validatePloydToml(t, files["ployd.toml"])
	jobs, _ := toml["jobs"].([]map[string]any)
	if len(jobs) != 10 {
		t.Errorf("ployd.toml has %d jobs, want 10", len(jobs))
	}

	// Middleware: a cookie check with a matcher.
	mw := string(files["middleware.ts"])
	if !strings.Contains(mw, "req.cookies.get(SESSION_COOKIE)") || !strings.Contains(mw, "matcher:") {
		t.Error("middleware.ts is not a cookie check with a matcher")
	}

	// next.config: standalone, and the .pptx traced into the file route.
	nc := string(files["next.config.mjs"])
	if !strings.Contains(nc, `output: "standalone"`) || !strings.Contains(nc, "outputFileTracingIncludes") ||
		!strings.Contains(nc, `"./`+gen.SampleFile+`"`) {
		t.Errorf("next.config.mjs:\n%s", nc)
	}
	pptx := files[gen.SampleFile]
	zr, err := zip.NewReader(bytes.NewReader(pptx), int64(len(pptx)))
	if err != nil {
		t.Fatalf("%s is not a zip: %v", gen.SampleFile, err)
	}
	if len(zr.File) == 0 || zr.File[0].Name != "[Content_Types].xml" {
		t.Errorf("%s has no [Content_Types].xml first", gen.SampleFile)
	}
	if !strings.Contains(string(files["app/"+gen.SampleFileRoute+"/route.ts"]), gen.SampleFile) {
		t.Error("the file route does not read the .pptx")
	}

	// Env: 37 names, read only in lib/env.ts, all in .env.example.
	read := map[string]bool{}
	for p, b := range files {
		if !strings.HasSuffix(p, ".ts") && !strings.HasSuffix(p, ".tsx") {
			continue
		}
		for _, m := range envRefRE.FindAllStringSubmatch(string(b), -1) {
			if p != "lib/env.ts" {
				t.Errorf("%s reads process.env.%s outside lib/env.ts", p, m[1])
			}
			read[m[1]] = true
		}
	}
	example := map[string]bool{}
	for _, line := range strings.Split(string(files[".env.example"]), "\n") {
		if name, _, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			if example[name] {
				t.Errorf(".env.example lists %s twice", name)
			}
			example[name] = true
		}
	}
	if len(read) != 37 || len(example) != 37 {
		t.Errorf("%d env names read, %d in .env.example, want 37 each", len(read), len(example))
	}
	for n := range read {
		if !example[n] {
			t.Errorf("%s is read but not in .env.example", n)
		}
	}
	if !read["CRON_SECRET"] || !read["CACHE_REST_URL"] {
		t.Error("CRON_SECRET or CACHE_REST_URL is not read")
	}

	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(files["package.json"], &pkg); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pkg.Dependencies["next"], "14.") || pkg.Dependencies["@vercel/functions"] == "" ||
		pkg.Dependencies[gen.PloydFunctions] != gen.FunctionsDependency {
		t.Errorf("dependencies %v: want next 14, @vercel/functions and @ployd/functions %s", pkg.Dependencies, gen.FunctionsDependency)
	}
	// The lockfile links the vendored package (npm ci installs it as is).
	var lock struct {
		Packages map[string]struct {
			Resolved string `json:"resolved"`
			Link     bool   `json:"link"`
			Name     string `json:"name"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(files["package-lock.json"], &lock); err != nil {
		t.Fatal(err)
	}
	if l := lock.Packages["node_modules/@ployd/functions"]; !l.Link || l.Resolved != gen.FunctionsVendorDir ||
		lock.Packages[gen.FunctionsVendorDir].Name != gen.PloydFunctions {
		t.Errorf("package-lock.json does not link %s to %s", gen.PloydFunctions, gen.FunctionsVendorDir)
	}
	if _, ok := files[gen.FunctionsVendorDir+"/package.json"]; !ok {
		t.Errorf("%s is not vendored", gen.FunctionsVendorDir)
	}

	// The pre-deploy command, its script, traced into the standalone
	// output, and the sink the health route reads.
	deploy, _ := toml["deploy"].(map[string]any)
	if deploy["pre"] != gen.PreDeployCommand {
		t.Errorf("ployd.toml [deploy] pre = %v, want %q", deploy["pre"], gen.PreDeployCommand)
	}
	if !strings.Contains(string(files["scripts/pre-deploy.mjs"]), gen.PreDeploySink) ||
		!strings.Contains(string(files["lib/predeploy.ts"]), gen.PreDeploySink) {
		t.Error("the pre-deploy script and lib/predeploy.ts do not share the sink address")
	}
	if !strings.Contains(nc, `"./scripts/pre-deploy.mjs"`) {
		t.Error("next.config.mjs does not trace scripts/pre-deploy.mjs into the standalone output")
	}
	if string(files[gen.PublicFile]) != gen.PublicText {
		t.Errorf("%s is not the public file", gen.PublicFile)
	}
	if _, ok := files["app/layout.tsx"]; !ok {
		t.Error("no app/layout.tsx (App Router)")
	}
}

func TestViteReactGenerator(t *testing.T) {
	a, b := gen.ViteReact(gen.ViteReact50kLines), gen.ViteReact(gen.ViteReact50kLines)
	lines := 0
	for p, body := range a {
		if !bytes.Equal(body, b[p]) {
			t.Fatalf("%s differs between runs", p)
		}
		if !strings.HasPrefix(p, gen.ViteReactDir+"/") || !strings.HasSuffix(p, ".jsx") {
			t.Errorf("generated %s", p)
		}
		lines += bytes.Count(body, []byte("\n"))
	}
	if lines != gen.ViteReact50kLines {
		t.Errorf("%d lines, want %d", lines, gen.ViteReact50kLines)
	}
	if _, err := fs.Stat(fixtures.Bench("vite-react-50k"), "src/generated"); err == nil {
		t.Error("vite-react-50k's generated components are embedded")
	}
}
