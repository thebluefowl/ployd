// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package fixtures_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/test/fixtures"
)

// The vite-spa fixture is a repository: sources and a lockfile, no build
// output or dependencies, and vite as its only dependency.
func TestViteSPAFixture(t *testing.T) {
	fsys := fixtures.ViteSPA()
	var paths []string
	if err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			paths = append(paths, p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"index.html", "package.json", "package-lock.json", "ployd.toml", "src/main.js", "src/message.js", "src/style.css"} {
		if _, err := fs.Stat(fsys, want); err != nil {
			t.Errorf("%s missing: %v", want, err)
		}
	}
	for _, p := range paths {
		if strings.HasPrefix(p, "node_modules/") || strings.HasPrefix(p, "dist/") {
			t.Errorf("embedded %s", p)
		}
	}
	b, err := fs.ReadFile(fsys, "package.json")
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
		Scripts         map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		t.Fatal(err)
	}
	if len(pkg.Dependencies) != 0 || len(pkg.DevDependencies) != 1 || pkg.DevDependencies["vite"] == "" {
		t.Errorf("dependencies %v, devDependencies %v: want vite only", pkg.Dependencies, pkg.DevDependencies)
	}
	if pkg.Scripts["build"] == "" {
		t.Error("no build script")
	}
	html, _ := fs.ReadFile(fsys, "index.html")
	if !strings.Contains(string(html), fixtures.ViteSPAText) {
		t.Errorf("index.html lacks %q", fixtures.ViteSPAText)
	}
}

// ployd.toml in the fixture is valid against contracts/ployd.schema.json.
func TestViteSPAPloydToml(t *testing.T) {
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
	src, err := fs.ReadFile(fixtures.ViteSPA(), "ployd.toml")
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
}
