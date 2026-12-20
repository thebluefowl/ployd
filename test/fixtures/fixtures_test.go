// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package fixtures_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/internal/build/plan"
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

// The express-app fixture (WP-13): a repository with a lockfile, Express
// as its only dependency, a start script, and a ployd.toml that plans a
// node-server with a health path.
func TestExpressAppFixture(t *testing.T) {
	fsys := fixtures.ExpressApp()
	for _, want := range []string{"package.json", "package-lock.json", "ployd.toml", "server.js"} {
		if _, err := fs.Stat(fsys, want); err != nil {
			t.Errorf("%s missing: %v", want, err)
		}
	}
	b, _ := fs.ReadFile(fsys, "package.json")
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
		Scripts      map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		t.Fatal(err)
	}
	if len(pkg.Dependencies) != 1 || pkg.Dependencies["express"] == "" || pkg.Scripts["start"] == "" {
		t.Errorf("package.json %s", b)
	}
	srv, _ := fs.ReadFile(fsys, "server.js")
	if !strings.Contains(string(srv), fixtures.ExpressAppText) || !strings.Contains(string(srv), "/healthz") {
		t.Error("server.js does not answer the fixture text and /healthz")
	}
	p, err := plan.Resolve(plan.Dir("express-app"), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workload != plan.WorkloadNodeServer || p.Server.HealthPath != "/healthz" || p.Server.Port != 3000 || p.Node != "24" {
		t.Fatalf("plan %+v %+v", p, p.Server)
	}
	found := false
	for _, r := range fixtures.Repos() {
		found = found || r.Name == "express-app"
	}
	if !found {
		t.Error("the fake GitHub does not serve acme/express-app")
	}
}

// WP-29: worker-app plans a worker (no port, two replicas, a 20 s grace),
// and image-app plans an image project that builds nothing.
func TestWorkerAndImageFixtures(t *testing.T) {
	for _, dir := range []string{"worker-app", "image-app"} {
		b, err := os.ReadFile(dir + "/ployd.toml")
		if err != nil {
			t.Fatal(err)
		}
		validatePloydToml(t, b)
	}
	p, err := plan.Resolve(plan.Dir("worker-app"), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workload != plan.WorkloadWorker || p.Worker.Replicas != 2 || p.Server.ShutdownGraceSeconds != 20 || p.Server.Start != "node worker.js" {
		t.Fatalf("worker plan %+v %+v", p, p.Server)
	}
	w, _ := fs.ReadFile(fixtures.WorkerApp(), "worker.js")
	if !strings.Contains(string(w), `"v1"`) || !strings.Contains(fixtures.WorkerAppLog, "v1") {
		t.Error("worker.js does not log its generation")
	}
	p, err = plan.Resolve(plan.Dir("image-app"), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workload != plan.WorkloadImage || p.Server.Port != 8080 || !strings.Contains(p.Image.Ref, "@sha256:") {
		t.Fatalf("image plan %+v %+v", p, p.Server)
	}
}

// WP-29: manifests-app and helm-app plan render-only workloads whose bundle
// service and port exist (internal/build/render renders them in its tests).
func TestManifestsAndHelmFixtures(t *testing.T) {
	for _, dir := range []string{"manifests-app", "helm-app"} {
		b, err := os.ReadFile(dir + "/ployd.toml")
		if err != nil {
			t.Fatal(err)
		}
		validatePloydToml(t, b)
	}
	p, err := plan.Resolve(plan.Dir("manifests-app"), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workload != plan.WorkloadManifests || p.Manifests.Path != "k8s" || p.Manifests.Expose.Service != "web" || p.Manifests.Expose.Port != 80 {
		t.Fatalf("manifests plan %+v %+v", p, p.Manifests)
	}
	p, err = plan.Resolve(plan.Dir("helm-app"), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workload != plan.WorkloadHelm || p.Helm.Chart != "chart" || p.Helm.Values[0] != "values.yaml" || p.Helm.Expose.Service != "hello-web" {
		t.Fatalf("helm plan %+v %+v", p, p.Helm)
	}
}

// WP-29: stateful-app plans a stateful workload with a 1Gi volume, and
// sidecar-app a node-server with one native nginx sidecar.
func TestStatefulAndSidecarFixtures(t *testing.T) {
	for _, dir := range []string{"stateful-app", "sidecar-app"} {
		b, err := os.ReadFile(dir + "/ployd.toml")
		if err != nil {
			t.Fatal(err)
		}
		validatePloydToml(t, b)
	}
	p, err := plan.Resolve(plan.Dir("stateful-app"), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workload != plan.WorkloadStateful || p.Stateful.Size != "1Gi" || p.Stateful.MountPath != "/data" || p.Server.Port != 3000 {
		t.Fatalf("stateful plan %+v %+v", p, p.Stateful)
	}
	p, err = plan.Resolve(plan.Dir("sidecar-app"), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Workload != plan.WorkloadNodeServer || len(p.Sidecars) != 1 || !p.Sidecars[0].StartBefore || p.Sidecars[0].Ports[0] != 8080 {
		t.Fatalf("sidecar plan %+v %+v", p, p.Sidecars)
	}
	for dir, fsys := range map[string]fs.FS{"stateful-app": fixtures.StatefulApp(), "sidecar-app": fixtures.SidecarApp()} {
		b, _ := fs.ReadFile(fsys, "server.js")
		if !strings.Contains(string(b), `"v1"`) {
			t.Errorf("%s/server.js does not name its generation", dir)
		}
	}
}

// WP-15: next-isr is a repository (no build output), a Next.js server
// whose config does not say standalone (the builder adds it), with a
// public file and maxDuration on its health route.
func TestNextISRFixture(t *testing.T) {
	fsys := fixtures.NextISR()
	for _, want := range []string{"package.json", "package-lock.json", "ployd.toml", "next.config.mjs", "app/isr/page.tsx",
		"app/api/revalidate/route.ts", "app/api/health/route.ts", "public/robots.txt"} {
		if _, err := fs.Stat(fsys, want); err != nil {
			t.Errorf("%s missing: %v", want, err)
		}
	}
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && (strings.HasPrefix(p, "node_modules") || strings.HasPrefix(p, ".next")) {
			t.Errorf("embedded %s", p)
		}
		return err
	})
	files := map[string]string{}
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := fs.ReadFile(fsys, p)
			files[p] = string(b)
		}
		return err
	})
	p, err := plan.Resolve(mapFiles(files), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Framework != "nextjs" || p.Server == nil || p.Server.Builder != plan.BuilderNextStandalone || p.Next.Standalone ||
		p.Server.HealthPath != "/api/health" || p.Server.RouteTimeoutSeconds != 45 || p.Install != "npm ci" {
		t.Fatalf("plan %+v server %+v next %+v", p, p.Server, p.Next)
	}
}

// mapFiles is plan.Files (and plan.Lister) over a map.
type mapFiles map[string]string

func (m mapFiles) Has(p string) bool { _, ok := m[p]; return ok }
func (m mapFiles) Read(p string) ([]byte, error) {
	v, ok := m[strings.TrimPrefix(p, "./")]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(v), nil
}
func (m mapFiles) Paths() []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
