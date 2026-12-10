// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package image_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/image"
	"github.com/thebluefowl/ployd/internal/build/plan"
)

func nextPlan() plan.Plan {
	return plan.Plan{Root: "apps/web", InstallDir: ".", Framework: "nextjs", Workload: plan.WorkloadNodeServer,
		PackageManager: "pnpm", Install: "pnpm install --frozen-lockfile", Build: "pnpm run build", Node: "22",
		Server: &plan.Server{Builder: plan.BuilderNextStandalone, Port: 3000}, Next: &plan.Next{}}
}

func TestNextDockerfile(t *testing.T) {
	df, err := image.NextDockerfile(nextPlan(), []string{"API_KEY", "DATABASE_URL"}, "prj_01/x", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"FROM docker.io/library/node:22-bookworm-slim AS build",
		"ARG PLOYD_SECRETS_HASH",
		"WORKDIR /src\nCOPY . .\nWORKDIR /src\nRUN --mount=type=cache,id=ployd-pm-prj_01x,target=/cache,sharing=locked --mount=type=secret,id=API_KEY,env=API_KEY --mount=type=secret,id=DATABASE_URL,env=DATABASE_URL [\"/bin/sh\", \"-c\", \"pnpm install --frozen-lockfile\"]",
		"WORKDIR /src/apps/web\nRUN ",
		`"pnpm run build"]`,
		"FROM scratch AS assets\nCOPY --from=build /out/static/ /",
		"FROM docker.io/library/node:22-bookworm-slim AS runtime",
		"COPY --from=build --chown=1000:1000 /out/app/ /app/\nCOPY --from=ployd-preload --chown=1000:1000 / /app/.ployd/functions/\n" +
			`ENV NODE_OPTIONS="--require /app/.ployd/functions/index.cjs"` + "\nUSER 1000:1000",
		"USER 1000:1000\nWORKDIR /app/apps/web\nCMD [\"node\", \"/app/.ployd-server.cjs\"]",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q:\n%s", want, df)
		}
	}
	// No secret is ever in the runtime stage.
	if rt := df[strings.Index(df, "AS runtime"):]; strings.Contains(rt, "secret") || strings.Contains(rt, "PLOYD_SECRETS_HASH") {
		t.Errorf("runtime stage:\n%s", rt)
	}
	if _, err := image.NextDockerfile(nextPlan(), []string{"BAD-NAME"}, "", true); err == nil {
		t.Error("bad env name accepted")
	}
	// ployd.toml's [build] command wins.
	p := nextPlan()
	p.Server.BuildCommand = "make web"
	df, _ = image.NextDockerfile(p, nil, "", false)
	if !strings.Contains(df, `"make web"]`) {
		t.Errorf("build command:\n%s", df)
	}
	// An app at the workspace root runs in /app.
	single := nextPlan()
	single.Root = "."
	if df, _ := image.NextDockerfile(single, nil, "", true); strings.Contains(df, "WORKDIR /app/") {
		t.Errorf("working directory of a single app:\n%s", df)
	}
	// Without the preload, nothing of it is in the image.
	if strings.Contains(df, "ployd-preload") || strings.Contains(df, "NODE_OPTIONS") {
		t.Errorf("preload without preload:\n%s", df)
	}
}

func TestNextBuildctlArgs(t *testing.T) {
	o := image.NextBuildOptions{Addr: image.DefaultAddr, Context: "/w/src", WorkDir: "/w/next-image", ImageRef: "r/a/b:t",
		AssetsDir: "/w/static", SecretsHash: "abc", Names: []string{"B", "A"}, Insecure: true, PreloadDir: "/w/next-image/.ployd/functions"}
	a := strings.Join(image.NextBuildctlArgs(o, "assets"), " ")
	if !strings.Contains(a, "--frontend dockerfile.v0") || !strings.Contains(a, "--opt target=assets") ||
		!strings.Contains(a, "--output type=local,dest=/w/static") || strings.Contains(a, "push=true") ||
		!strings.Contains(a, "--secret id=A,env=A --secret id=B,env=B") || !strings.Contains(a, "build-arg:PLOYD_SECRETS_HASH=abc") ||
		!strings.Contains(a, "--local ployd-preload=/w/next-image/.ployd/functions --opt context:ployd-preload=local:ployd-preload") {
		t.Fatalf("assets args %s", a)
	}
	r := image.NextBuildctlArgs(o, "runtime")
	if !slices.Contains(r, "type=image,name=r/a/b:t,push=true,oci-mediatypes=true,compression=zstd,registry.insecure=true") ||
		!slices.Contains(r, "/w/next-image/"+image.MetadataFile) {
		t.Fatalf("runtime args %v", r)
	}
}

// The wrapper keeps the app's own config and adds output: "standalone",
// for CommonJS, ES modules, a function config and no config at all; node
// loads each (as Next.js would) when it is installed.
func TestPrepareNextConfig(t *testing.T) {
	cases := []struct {
		name, file, body, moduleType string
	}{
		{"commonjs object", "next.config.js", "module.exports = { basePath: '/docs' };\n", ""},
		{"commonjs function", "next.config.js", "module.exports = (phase) => ({ basePath: '/docs', env: { P: phase } });\n", ""},
		{"esm .mjs", "next.config.mjs", "export default { basePath: '/docs' };\n", ""},
		{"esm .js in a module package", "next.config.js", "export default async () => ({ basePath: '/docs' });\n", "module"},
		{"none", "", "", ""},
	}
	node, nodeErr := exec.LookPath("node")
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.file != "" {
				if err := os.WriteFile(filepath.Join(dir, c.file), []byte(c.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.moduleType == "module" {
				_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"type":"module"}`), 0o600)
			}
			written, err := image.PrepareNextConfig(dir, &plan.Next{ConfigFile: c.file, ModuleType: c.moduleType})
			if err != nil {
				t.Fatal(err)
			}
			if c.file != "" {
				if written != c.file {
					t.Fatalf("wrote %q", written)
				}
				if b, _ := os.ReadFile(filepath.Join(dir, image.WrappedNextConfig(c.file))); string(b) != c.body {
					t.Fatalf("the app's config was changed: %q", b)
				}
			}
			if nodeErr != nil {
				t.Skip("node is not installed")
			}
			script := `const u = require("url"); import(u.pathToFileURL(process.argv[1]).href).then(async (m) => {
  let c = m.default; if (typeof c === "function") c = await c("phase-production-build", {});
  process.stdout.write(JSON.stringify(c)); }).catch((e) => { console.error(e); process.exit(1); });`
			out, err := exec.Command(node, "-e", script, filepath.Join(dir, written)).CombinedOutput() //nolint:gosec // test
			if err != nil {
				t.Fatalf("node: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), `"output":"standalone"`) || (c.file != "" && !strings.Contains(string(out), `"basePath":"/docs"`)) {
				t.Fatalf("config %s", out)
			}
		})
	}
	// Already standalone: untouched.
	dir := t.TempDir()
	if w, err := image.PrepareNextConfig(dir, &plan.Next{ConfigFile: "next.config.mjs", Standalone: true}); err != nil || w != "" {
		t.Fatalf("%q %v", w, err)
	}
}
