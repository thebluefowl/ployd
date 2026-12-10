// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/source"
)

func resolve(t *testing.T, files map[string]string, proj plan.Project) plan.Plan {
	t.Helper()
	s, err := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, files)))
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Resolve(s, proj)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestViteNPM(t *testing.T) {
	p := resolve(t, map[string]string{
		"package.json":      `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"^7"}}`,
		"package-lock.json": `{}`,
		".nvmrc":            "v22.3.0\n",
	}, plan.Project{})
	want := plan.Plan{Root: ".", Framework: "vite", Workload: "spa", PackageManager: "npm", InstallDir: ".",
		Install: "npm ci", Build: "npm run build", Output: "dist", Node: "22",
		NodeRequest: plan.NodeRequest{Source: ".nvmrc", Value: "v22.3.0"}, Sync: map[string]any{}}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("plan = %+v\nwant  %+v", p, want)
	}
}

func TestPnpmMonorepoAndToml(t *testing.T) {
	p := resolve(t, map[string]string{
		"pnpm-lock.yaml":        "lockfileVersion: 9",
		"pnpm-workspace.yaml":   "packages: [apps/*]",
		"package.json":          `{"private":true}`,
		"apps/web/package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"^7"},"engines":{"node":">=20"}}`,
		"apps/web/ployd.toml": `
[build]
output = "out"
node = "24"
[spa]
fallback = false
[[redirects]]
source = "/old"
destination = "/new"
[[headers]]
source = "/assets/*"
cache = "public, max-age=31536000, immutable"
values = { X-Frame-Options = "DENY" }
[[routes]]
source = "/api/*"
destination = "https://api.example.com/:splat"
`,
	}, plan.Project{Root: "apps/web"})
	if p.Root != "apps/web" || p.PackageManager != "pnpm" || p.InstallDir != "." || p.Install != "pnpm install --frozen-lockfile" ||
		p.Build != "pnpm run build" || p.Output != "out" || p.Node != "24" {
		t.Fatalf("plan = %+v", p)
	}
	got, _ := json.Marshal(p.Sync)
	want := `{"fallback":null,"headers":[{"headers":{"Cache-Control":"public, max-age=31536000, immutable","X-Frame-Options":"DENY"},"source":"/assets/*"}],"redirects":[{"destination":"/new","source":"/old","status":308}],"routes":[{"destination":"https://api.example.com/:splat","source":"/api/*"}]}`
	if string(got) != want {
		t.Fatalf("sync = %s", got)
	}
}

func TestDetection(t *testing.T) {
	cases := []struct {
		files                           map[string]string
		framework, workload, output, pm string
	}{
		{map[string]string{"index.html": "x"}, "static", "spa", ".", "none"},
		{map[string]string{"package.json": `{"dependencies":{"react-scripts":"5"},"scripts":{"build":"react-scripts build"}}`, "yarn.lock": ""}, "create-react-app", "spa", "build", "yarn"},
		{map[string]string{"package.json": `{"dependencies":{"next":"15"}}`}, "nextjs", "node-server", "out", "npm"},
		{map[string]string{"package.json": `{"scripts":{"start":"node server.js"}}`}, "node", "node-server", "dist", "npm"},
	}
	for _, c := range cases {
		p := resolve(t, c.files, plan.Project{})
		if p.Framework != c.framework || p.Workload != c.workload || p.Output != c.output || p.PackageManager != c.pm {
			t.Errorf("%v: got %+v", c.files, p)
		}
	}
}

func TestProjectSettingsAndRefusals(t *testing.T) {
	p := resolve(t, map[string]string{"package.json": `{"devDependencies":{"vite":"7"}}`}, plan.Project{Framework: "vue", NodeVersion: "22"})
	if p.Framework != "vue" || p.Node != "22" || p.Install != "npm install" {
		t.Fatalf("plan = %+v", p)
	}
	s, _ := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, map[string]string{"ployd.toml": "[build]\noutput = \"../x\""})))
	if _, err := plan.Resolve(s, plan.Project{}); err == nil {
		t.Fatal("output outside the root accepted")
	}
	if _, err := plan.Resolve(s, plan.Project{Root: "../up"}); err == nil {
		t.Fatal("root outside the repo accepted")
	}
	_, err := plan.NotImplementedServerBuilder{}.BuildImage(t.Context(), p, "", "")
	if !errors.Is(err, plan.ErrNotImplemented) {
		t.Fatalf("server builder: %v", err)
	}
}

// WP-13: Node servers are detected by framework and start script.
func TestServerDetection(t *testing.T) {
	cases := []struct {
		name      string
		pkg       string
		framework string
		flavor    string
		grace     int64
	}{
		{"express with a build script", `{"scripts":{"build":"tsc","start":"node dist/index.js"},"dependencies":{"express":"^5"}}`, "node", "express", 30},
		{"fastify", `{"scripts":{"start":"node app.js"},"dependencies":{"fastify":"^5"}}`, "node", "fastify", 30},
		{"generic node, start only", `{"scripts":{"start":"node index.js"}}`, "node", "node", 30},
		{"next", `{"scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"15","react":"19"}}`, "nextjs", "nextjs", 90},
		{"nest", `{"scripts":{"build":"nest build","start":"node dist/main"},"dependencies":{"@nestjs/core":"11"}}`, "nestjs", "nestjs", 30},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := resolve(t, map[string]string{"package.json": c.pkg, "package-lock.json": `{}`}, plan.Project{})
			if p.Framework != c.framework || p.Workload != plan.WorkloadNodeServer || p.Server == nil ||
				p.Server.Flavor != c.flavor || p.Server.Port != 3000 || p.Server.HealthPath != "" ||
				p.Server.ShutdownGraceSeconds != c.grace {
				t.Fatalf("plan %+v server %+v", p, p.Server)
			}
		})
	}
	// SPA frameworks win over a dev server dependency; no start script is no server.
	for _, pkg := range []string{
		`{"scripts":{"build":"vite build","start":"node server.js"},"dependencies":{"express":"4"},"devDependencies":{"vite":"7"}}`,
		`{"scripts":{"build":"tsc"},"dependencies":{"express":"4"}}`,
	} {
		if p := resolve(t, map[string]string{"package.json": pkg}, plan.Project{}); p.Workload != plan.WorkloadSPA || p.Server != nil {
			t.Errorf("%s: %+v", pkg, p)
		}
	}
}

func TestServerToml(t *testing.T) {
	p := resolve(t, map[string]string{
		"package.json": `{"scripts":{"start":"node index.js"},"dependencies":{"express":"5"}}`,
		"ployd.toml": `
[build]
install = "npm ci --omit=dev"
command = "npm run compile"
[server]
start = "node build/index.js"
port = 8080
health_path = "/healthz"
shutdown_grace = "45s"
route_timeout = "2m"
`}, plan.Project{})
	want := &plan.Server{Flavor: "express", Start: "node build/index.js", Port: 8080, HealthPath: "/healthz",
		ShutdownGraceSeconds: 45, RouteTimeoutSeconds: 120, InstallCommand: "npm ci --omit=dev", BuildCommand: "npm run compile",
		Builder: plan.BuilderRailpack}
	if !reflect.DeepEqual(p.Server, want) {
		t.Fatalf("server %+v\nwant   %+v", p.Server, want)
	}
	// The framework can also be forced, and bad values are refused.
	if p := resolve(t, map[string]string{"package.json": `{}`, "ployd.toml": "[build]\nframework = \"node\"\n"}, plan.Project{}); p.Workload != plan.WorkloadNodeServer {
		t.Fatalf("forced node: %+v", p)
	}
	for _, bad := range []string{"port = 70000", `health_path = "healthz"`, `shutdown_grace = "soon"`, `route_timeout = "0s"`} {
		s, _ := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, map[string]string{
			"package.json": `{"scripts":{"start":"x"}}`, "ployd.toml": "[server]\n" + bad + "\n"})))
		if _, err := plan.Resolve(s, plan.Project{}); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
