// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package vercelimport_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/vercelimport"
	"github.com/thebluefowl/ployd/test/fixtures"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func validate(t *testing.T, tomlBytes []byte) {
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
	sch, err := c.Compile(contracts.PloydSchema)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if _, err := toml.Decode(string(tomlBytes), &v); err != nil {
		t.Fatalf("output is not TOML: %v\n%s", err, tomlBytes)
	}
	j, _ := json.Marshal(v)
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(j))
	if err != nil {
		t.Fatal(err)
	}
	if err := sch.Validate(doc); err != nil {
		t.Errorf("schema: %v\n%s", err, tomlBytes)
	}
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := "testdata/" + name + ".toml"
	if *update {
		if err := os.WriteFile(p, got, 0o644); err != nil { //nolint:gosec // golden file
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs (go test -update):\n%s", p, got)
	}
}

// mapFiles serves a source tree from memory.
type mapFiles map[string][]byte

func (m mapFiles) Has(p string) bool { _, ok := m[p]; return ok }
func (m mapFiles) Read(p string) ([]byte, error) {
	if b, ok := m[p]; ok {
		return b, nil
	}
	return nil, fs.ErrNotExist
}

// Acceptance (WP-26): the Finmo-shaped fixture converts to a ployd.toml that
// the builder plans exactly as it plans the fixture's own.
func TestNextAppShape(t *testing.T) {
	fsys := fixtures.Bench("next-app-shape")
	vj, _ := fs.ReadFile(fsys, "vercel.json")
	pj, _ := fs.ReadFile(fsys, "package.json")
	out, warnings, err := vercelimport.Convert(vj, pj)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings: %v", warnings)
	}
	golden(t, "next-app-shape", out)
	validate(t, out)

	tree := mapFiles{}
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			tree[p], err = fs.ReadFile(fsys, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err := plan.Resolve(tree, plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	tree["ployd.toml"] = out
	got, err := plan.Resolve(tree, plan.Project{})
	if err != nil {
		t.Fatalf("builder rejects the output: %v", err)
	}
	if got.Framework != want.Framework || !reflect.DeepEqual(got.Jobs, want.Jobs) || len(got.Jobs) != 10 {
		t.Errorf("plan differs: framework %q/%q, jobs %d/%d", got.Framework, want.Framework, len(got.Jobs), len(want.Jobs))
	}
}

func TestRoutesRedirectsHeaders(t *testing.T) {
	vj := `{
  "$schema": "https://openapi.vercel.sh/vercel.json",
  "framework": "vite",
  "buildCommand": "pnpm build",
  "installCommand": "pnpm i --frozen-lockfile",
  "outputDirectory": "dist",
  "rewrites": [
    {"source": "/api/:path*", "destination": "https://api.example.com/:path*"},
    {"source": "/(.*)", "destination": "/index.html"},
    {"source": "/users/:id", "destination": "/profile/:id"},
    {"source": "/a", "destination": "/b", "has": [{"type": "header", "key": "x"}]},
    {"source": "/(a|b)/c", "destination": "/d"},
    {"source": "/x/:rest+", "destination": "/y"}
  ],
  "redirects": [
    {"source": "/old/:slug*", "destination": "/new/:slug*", "permanent": true},
    {"source": "/tmp", "destination": "/elsewhere"},
    {"source": "/gone", "destination": "/", "statusCode": 301},
    {"source": "/bad", "destination": "/", "statusCode": 399}
  ],
  "headers": [
    {"source": "/assets/(.*)", "headers": [{"key": "Cache-Control", "value": "public, max-age=31536000, immutable"}]},
    {"source": "/(.*)", "headers": [{"key": "X-Frame-Options", "value": "DENY"}, {"key": "Cache-Control", "value": "no-store"}, {"key": "bad name", "value": "v"}]}
  ],
  "functions": {"api/*.js": {"maxDuration": 30}},
  "regions": ["iad1"],
  "crons": [{"path": "/api/a/b", "schedule": "0 * * * *"}, {"path": "/x/b", "schedule": "0 0 * * *"}, {"path": "/bad", "schedule": "* *"}]
}`
	out, warnings, err := vercelimport.Convert([]byte(vj), nil)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "routes", out)
	validate(t, out)
	for _, want := range []string{"functions:", "regions:", "has", "(a|b)", "rest+", "399", "bad name", "crons[2]"} {
		found := false
		for _, w := range warnings {
			found = found || strings.Contains(w, want)
		}
		if !found {
			t.Errorf("no warning mentions %q: %v", want, warnings)
		}
	}
	if len(warnings) != 8 {
		t.Errorf("%d warnings: %v", len(warnings), warnings)
	}
	if _, err := plan.Resolve(mapFiles{"ployd.toml": out}, plan.Project{}); err != nil {
		t.Errorf("builder rejects the output: %v", err)
	}
}

func TestEmptyAndBad(t *testing.T) {
	out, warnings, err := vercelimport.Convert(nil, []byte(`{"dependencies":{"next":"14"}}`))
	if err != nil || len(warnings) != 0 || !strings.Contains(string(out), `framework = "nextjs"`) {
		t.Errorf("%s %v %v", out, warnings, err)
	}
	validate(t, out)
	if _, _, err := vercelimport.Convert([]byte(`{`), nil); err == nil {
		t.Error("bad vercel.json accepted")
	}
	if _, _, err := vercelimport.Convert(nil, []byte(`[`)); err == nil {
		t.Error("bad package.json accepted")
	}
}
