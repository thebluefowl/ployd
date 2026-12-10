// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan_test

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/build/plan"
)

const nextPkg = `{"scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"14.2.35","react":"18","react-dom":"18"}}`

func TestNextExportIsSPA(t *testing.T) {
	p := resolve(t, map[string]string{
		"package.json":      nextPkg,
		"package-lock.json": `{}`,
		"next.config.mjs":   "/** @type {import('next').NextConfig} */\nexport default { output: 'export', images: { unoptimized: true } };\n",
	}, plan.Project{})
	if p.Framework != "nextjs" || p.Workload != plan.WorkloadSPA || p.Output != "out" || p.Server != nil ||
		p.Next == nil || !p.Next.Export || p.Build != "npm run build" {
		t.Fatalf("plan %+v next %+v", p, p.Next)
	}
}

func TestNextServerIsStandalone(t *testing.T) {
	cases := []struct {
		name, file, config, moduleType string
		standalone                     bool
	}{
		{"no config", "", "", "", false},
		{"commonjs, not standalone", "next.config.js", "module.exports = { reactStrictMode: true };\n", "", false},
		{"esm standalone", "next.config.mjs", "export default { output: \"standalone\" };\n", "", true},
		{"commented out export", "next.config.mjs", "export default {\n  // output: 'export',\n};\n", "", false},
		{"typescript", "next.config.ts", "const c = { output: `standalone` };\nexport default c;\n", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]string{"package.json": nextPkg, "package-lock.json": `{}`}
			if c.file != "" {
				files[c.file] = c.config
			}
			p := resolve(t, files, plan.Project{})
			if p.Workload != plan.WorkloadNodeServer || p.Server == nil || p.Server.Builder != plan.BuilderNextStandalone ||
				p.Server.ShutdownGraceSeconds != 90 || p.Next == nil || p.Next.Export ||
				p.Next.ConfigFile != c.file || p.Next.Standalone != c.standalone {
				t.Fatalf("plan %+v server %+v next %+v", p, p.Server, p.Next)
			}
		})
	}
	p := resolve(t, map[string]string{"package.json": `{"type":"module","dependencies":{"next":"15"}}`}, plan.Project{})
	if p.Next.ModuleType != "module" {
		t.Fatalf("module type %+v", p.Next)
	}
}

func TestRouteTimeoutFromMaxDuration(t *testing.T) {
	files := map[string]string{
		"package.json":                nextPkg,
		"package-lock.json":           `{}`,
		"app/api/health/route.ts":     "export const dynamic = 'force-dynamic';\nexport async function GET() {}\n",
		"app/api/slow/route.ts":       "export const maxDuration = 120;\n",
		"app/api/fast/route.js":       "export const maxDuration = 30;\n",
		"app/reports/page.tsx":        "export const maxDuration: number = 45;\n",
		"app/api/commented/route.ts":  "// export const maxDuration = 900;\n",
		"lib/helper.ts":               "export const maxDuration = 999; // not a segment file\n",
		"pages/api/legacy.ts":         "export const maxDuration = 200\n",
		"node_modules/x/app/route.js": "export const maxDuration = 800;\n",
		"app/api/other/route.ts.orig": "export const maxDuration = 700;\n",
		"vercel.json":                 `{"functions":{"app/api/slow/route.ts":{"maxDuration":150}}}`,
	}
	p := resolve(t, files, plan.Project{})
	if p.Server.RouteTimeoutSeconds != 200 {
		t.Fatalf("route timeout %d, want 200 (pages/api/legacy.ts)", p.Server.RouteTimeoutSeconds)
	}
	delete(files, "pages/api/legacy.ts")
	if p := resolve(t, files, plan.Project{}); p.Server.RouteTimeoutSeconds != 150 {
		t.Fatalf("route timeout %d, want 150 (vercel.json)", p.Server.RouteTimeoutSeconds)
	}
	// ployd.toml wins.
	files["ployd.toml"] = "[server]\nroute_timeout = \"75s\"\n"
	if p := resolve(t, files, plan.Project{}); p.Server.RouteTimeoutSeconds != 75 {
		t.Fatalf("route timeout %d, want 75 (ployd.toml)", p.Server.RouteTimeoutSeconds)
	}
	// None: the default (0 → 60 s at the gateway).
	if p := resolve(t, map[string]string{"package.json": nextPkg}, plan.Project{}); p.Server.RouteTimeoutSeconds != 0 {
		t.Fatalf("route timeout %d", p.Server.RouteTimeoutSeconds)
	}
	// In a monorepo only the app's own routes count.
	p = resolve(t, map[string]string{
		"package-lock.json":           `{}`,
		"package.json":                `{"private":true}`,
		"apps/web/package.json":       nextPkg,
		"apps/web/app/api/a/route.ts": "export const maxDuration = 90;\n",
		"apps/other/app/api/route.ts": "export const maxDuration = 300;\n",
	}, plan.Project{Root: "apps/web"})
	if p.Server.RouteTimeoutSeconds != 90 {
		t.Fatalf("monorepo route timeout %d", p.Server.RouteTimeoutSeconds)
	}
}

func TestNestJSProfile(t *testing.T) {
	p := resolve(t, map[string]string{
		"package.json":      `{"scripts":{"build":"nest build"},"dependencies":{"@nestjs/core":"11","@nestjs/terminus":"11"},"devDependencies":{"@nestjs/cli":"11"}}`,
		"package-lock.json": `{}`,
	}, plan.Project{})
	if p.Framework != "nestjs" || p.Workload != plan.WorkloadNodeServer || p.Build != "npm run build" ||
		p.Server.Start != "node dist/main" || p.Server.HealthPath != plan.NestHealthPath || p.Server.Port != 3000 ||
		p.Server.Builder != plan.BuilderRailpack {
		t.Fatalf("plan %+v server %+v", p, p.Server)
	}
	// Without terminus: a TCP check; ployd.toml still wins.
	p = resolve(t, map[string]string{
		"package.json": `{"dependencies":{"@nestjs/core":"11"}}`,
		"ployd.toml":   "[server]\nstart = \"node dist/src/main.js\"\nhealth_path = \"/ready\"\n",
	}, plan.Project{})
	if p.Server.Start != "node dist/src/main.js" || p.Server.HealthPath != "/ready" {
		t.Fatalf("server %+v", p.Server)
	}
	if p := resolve(t, map[string]string{"package.json": `{"dependencies":{"@nestjs/core":"11"}}`}, plan.Project{}); p.Server.HealthPath != "" {
		t.Fatalf("health without terminus: %q", p.Server.HealthPath)
	}
}

func TestNodeVersionSelection(t *testing.T) {
	cases := []struct {
		name   string
		files  map[string]string
		proj   string
		node   string
		source string
	}{
		{"default", nil, "", "24", "default"},
		{"ployd.toml wins over engines and .nvmrc", map[string]string{"ployd.toml": "[build]\nnode = \"26\"\n", ".nvmrc": "22", "engines": "22"}, "", "26", "ployd.toml"},
		{"engines over .nvmrc", map[string]string{"engines": "^22.11.0", ".nvmrc": "24"}, "", "22", "engines"},
		{".nvmrc", map[string]string{".nvmrc": "v26.1.0\n"}, "", "26", ".nvmrc"},
		{".node-version", map[string]string{".node-version": "22.12"}, "", "22", ".node-version"},
		{"project setting over engines", map[string]string{"engines": "22.x"}, "26", "26", "project"},
		{"range prefers the default line", map[string]string{"engines": ">=20"}, "", "24", "engines"},
		{"range without the default", map[string]string{"engines": ">=25"}, "", "26", "engines"},
		{"upper bound", map[string]string{"engines": ">=20 <24"}, "", "22", "engines"},
		{"or", map[string]string{"engines": "20.x || 22.x"}, "", "22", "engines"},
		{"hyphen", map[string]string{"engines": "22 - 26"}, "", "24", "engines"},
		{"lts alias", map[string]string{".nvmrc": "lts/jod"}, "", "22", ".nvmrc"},
		{"lts/*", map[string]string{".nvmrc": "lts/*"}, "", "24", ".nvmrc"},
		{"end-of-life line moves up", map[string]string{"engines": "18.x"}, "", "22", "engines"},
		{"eol caret", map[string]string{"engines": "^20.11"}, "", "22", "engines"},
		{"unknown text is skipped", map[string]string{"engines": "please", ".nvmrc": "24"}, "", "24", ".nvmrc"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]string{"package.json": `{"devDependencies":{"vite":"7"}}`}
			for k, v := range c.files {
				if k == "engines" {
					files["package.json"] = `{"devDependencies":{"vite":"7"},"engines":{"node":"` + v + `"}}`
					continue
				}
				files[k] = v
			}
			p := resolve(t, files, plan.Project{NodeVersion: c.proj})
			if p.Node != c.node || p.NodeRequest.Source != c.source {
				t.Fatalf("node %s from %+v, want %s from %s", p.Node, p.NodeRequest, c.node, c.source)
			}
		})
	}
}

func TestNodeNotes(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	notes := func(p plan.Plan) string { return strings.Join(plan.NodeNotes(p, now), "\n") }
	if n := notes(plan.Plan{Node: "24", NodeRequest: plan.NodeRequest{Source: "default"}}); n != "" {
		t.Fatalf("24 in 2026: %q", n)
	}
	// 22 ends on 2027-04-30: within six months.
	if n := notes(plan.Plan{Node: "22", NodeRequest: plan.NodeRequest{Source: "engines", Value: "22.x"}}); !strings.Contains(n, "reaches end of life on 2027-04-30") {
		t.Fatalf("22: %q", n)
	}
	// A request for 20 (end of life on 2026-04-30) built on 22.
	n := notes(plan.Plan{Node: "22", NodeRequest: plan.NodeRequest{Source: "engines", Value: "^20.11"}})
	if !strings.Contains(n, `Node.js 20 (engines "^20.11") has reached end of life; building with Node.js 22`) {
		t.Fatalf("20: %q", n)
	}
	// An odd line is not supported.
	n = notes(plan.Plan{Node: "26", NodeRequest: plan.NodeRequest{Source: ".nvmrc", Value: "25"}})
	if !strings.Contains(n, "Node.js 25 (.nvmrc \"25\") is not a supported line") {
		t.Fatalf("25: %q", n)
	}
	// Once 24 is past its end of life it says so.
	if n := strings.Join(plan.NodeNotes(plan.Plan{Node: "24"}, time.Date(2028, 5, 1, 0, 0, 0, 0, time.UTC)), ""); !strings.Contains(n, "reached end of life on 2028-04-30") {
		t.Fatalf("24 in 2028: %q", n)
	}
}

// The next-app-shape fixture and the NestJS fixture resolve as committed.
func TestFixturePlans(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	fixtures := filepath.Join(filepath.Dir(file), "..", "..", "..", "test", "fixtures")
	p, err := plan.Resolve(plan.Dir(filepath.Join(fixtures, "next-app-shape")), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Framework != "nextjs" || p.Server == nil || p.Server.Builder != plan.BuilderNextStandalone || !p.Next.Standalone ||
		p.Server.RouteTimeoutSeconds != 60 || p.Server.HealthPath != "/api/health" || p.Server.ShutdownGraceSeconds != 90 {
		t.Fatalf("next-app-shape plan %+v server %+v", p, p.Server)
	}
	if d := plan.MaxDuration(plan.Dir(filepath.Join(fixtures, "next-app-shape")), "."); d != 60 {
		t.Fatalf("next-app-shape maxDuration %d", d)
	}
	p, err = plan.Resolve(plan.Dir(filepath.Join(fixtures, "nestjs")), plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Framework != "nestjs" || p.Server == nil || p.Server.HealthPath != "/health" || p.Server.Start != "node dist/main.js" {
		t.Fatalf("nest plan %+v server %+v", p, p.Server)
	}
}
