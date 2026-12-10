// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/thebluefowl/ployd/internal/build/plan"
)

// Next.js standalone images (WP-15). Railpack would build a Next.js app,
// but the image would hold the whole app and the build's output would stay
// inside BuildKit; the static assets have to come out of the same build
// (a second next build makes a different build id). So Next.js uses a
// generated Dockerfile with BuildKit's built-in Dockerfile frontend:
//
//	build    node:<line>-bookworm-slim: install, `next build` (with the
//	         build-time env as secret mounts), then lay out /out/app (the
//	         standalone server with .next/static and public/ beside it) and
//	         /out/static (_next/static/... and public/'s files by URL path)
//	assets   FROM scratch with /out/static: exported to the build pod
//	         (--output type=local) for ployd-sync
//	runtime  node:<line>-bookworm-slim with /out/app, run as the node user
//
// BuildKit runs the build stage once; the second invocation (the image)
// is answered from its cache.

// NodeBaseImage is the base image of a Node.js line ("%s" is the line).
const NodeBaseImage = "docker.io/library/node:%s-bookworm-slim"

// NextDockerfileName is the generated Dockerfile in WorkDir.
const NextDockerfileName = "Dockerfile.ployd-next"

// NextLauncher is the runtime image's entry file: it makes the server
// listen on every address (Next.js reads HOSTNAME, which the container
// runtime sets to the pod's name) and starts the standalone server.js.
const NextLauncher = ".ployd-server.cjs"

// nextLayoutScript runs in the build stage at /src/<root> after the
// build. It finds the standalone server.js (at the top of
// .next/standalone, or under the app's path in a monorepo) and lays out
// /out/app and /out/static.
const nextLayoutScript = `set -eu
if [ ! -d .next/standalone ]; then
  echo "next build did not write .next/standalone (is output: 'standalone' overridden?)" >&2
  exit 1
fi
s=$(cd .next/standalone && find . -name server.js -not -path '*/node_modules/*' | awk '{ print length($0) " " $0 }' | sort -n | head -n 1 | cut -d' ' -f2-)
if [ -z "$s" ]; then
  echo ".next/standalone has no server.js" >&2
  exit 1
fi
d=$(dirname "$s")
mkdir -p /out/app /out/static/_next
cp -a .next/standalone/. /out/app/
mkdir -p "/out/app/$d/.next"
if [ -d .next/static ]; then
  cp -a .next/static "/out/app/$d/.next/static"
  cp -a .next/static /out/static/_next/static
fi
if [ -d public ]; then
  cp -a public "/out/app/$d/public"
  cp -a public/. /out/static/
fi
printf "process.env.HOSTNAME = process.env.PLOYD_LISTEN_HOST || '0.0.0.0';\nrequire('./%s/server.js');\n" "$d" > /out/app/` + NextLauncher + `
echo "standalone server: $s"
`

// cacheEnv are the package managers' cache locations on the build's
// cache mount.
// (pnpm's store only for pnpm: npm warns about a config it does not know).
func cacheEnv(pm string) []string {
	env := []string{"npm_config_cache=/cache/npm", "YARN_CACHE_FOLDER=/cache/yarn",
		"BUN_INSTALL_CACHE_DIR=/cache/bun", "COREPACK_HOME=/cache/corepack", "npm_config_update_notifier=false",
		"npm_config_fund=false", "npm_config_audit=false"}
	if pm == "pnpm" {
		env = append(env, "npm_config_store_dir=/cache/pnpm-store")
	}
	return env
}

// NextPreloadContext is the BuildKit named context holding the
// @ployd/functions preload (preload.go) for a Next.js image: its files are
// written to a directory of the build's work dir, never into the source.
const NextPreloadContext = "ployd-preload"

// NextDockerfile is the Dockerfile for p (a Next.js node-server plan).
// names are the build-time env vars, mounted as secrets on install and
// build; cacheID keys the package manager cache (the project). With
// preload, the runtime stage carries the @ployd/functions preload and
// loads it through NODE_OPTIONS, as every Railpack server image does, so
// waitUntil (from @ployd/functions or an unmodified @vercel/functions) is
// tracked and the pod answers /__ployd/inflight for the preStop drain.
func NextDockerfile(p plan.Plan, names []string, cacheID string, preload bool) (string, error) {
	if p.Node == "" {
		return "", errors.New("image: the plan names no Node.js line")
	}
	for _, n := range names {
		if !envNameRe.MatchString(n) {
			return "", fmt.Errorf("image: build env name %q cannot be a BuildKit secret", n)
		}
	}
	installDir, root := path.Clean("/src/"+p.InstallDir), path.Clean("/src/"+p.Root)
	install, build := p.Install, p.Build
	if p.Server != nil {
		install = firstNonEmpty(p.Server.InstallCommand, install)
		build = firstNonEmpty(p.Server.BuildCommand, build)
	}
	if build == "" {
		build = "npx --no-install next build"
	}
	mounts := "--mount=type=cache,id=ployd-pm-" + sanitizeID(cacheID) + ",target=/cache,sharing=locked"
	for _, n := range names {
		mounts += " --mount=type=secret,id=" + n + ",env=" + n
	}
	base := fmt.Sprintf(NodeBaseImage, p.Node)
	var b strings.Builder
	fmt.Fprintf(&b, "# Generated by ployd-build for a Next.js standalone server (WP-15).\n")
	fmt.Fprintf(&b, "FROM %s AS build\n", base)
	b.WriteString("ARG PLOYD_SECRETS_HASH\n")
	fmt.Fprintf(&b, "ENV CI=1 PLOYD=1 NEXT_TELEMETRY_DISABLED=1 %s\n", strings.Join(cacheEnv(p.PackageManager), " "))
	// Node.js 25+ no longer ships corepack (pnpm and Yarn need it).
	b.WriteString("RUN (command -v corepack >/dev/null 2>&1 || npm install -g --no-audit --no-fund corepack@0.34.0 >/dev/null) && corepack enable\n")
	b.WriteString("WORKDIR /src\nCOPY . .\n")
	fmt.Fprintf(&b, "WORKDIR %s\n", installDir)
	if install != "" {
		fmt.Fprintf(&b, "RUN %s %s\n", mounts, shellJSON(install))
	}
	fmt.Fprintf(&b, "WORKDIR %s\n", root)
	fmt.Fprintf(&b, "RUN %s %s\n", mounts, shellJSON(build))
	fmt.Fprintf(&b, "RUN %s\n", shellJSON(nextLayoutScript))
	b.WriteString("\nFROM scratch AS assets\nCOPY --from=build /out/static/ /\n")
	fmt.Fprintf(&b, "\nFROM %s AS runtime\n", base)
	b.WriteString("ENV NODE_ENV=production NEXT_TELEMETRY_DISABLED=1 HOSTNAME=0.0.0.0\n")
	b.WriteString("WORKDIR /app\nCOPY --from=build --chown=1000:1000 /out/app/ /app/\n")
	if preload {
		fmt.Fprintf(&b, "COPY --from=%s --chown=1000:1000 / /app/%s/\n", NextPreloadContext, PreloadDir)
		fmt.Fprintf(&b, "ENV NODE_OPTIONS=%q\n", PreloadOption)
	}
	b.WriteString("USER 1000:1000\n")
	// The working directory is the app's own directory in the standalone
	// output (where Next.js puts server.js for an app under the workspace
	// root), so ployd.toml's [deploy] pre (`node scripts/x.mjs`), which the
	// operator runs on this image without a working directory of its own,
	// finds the app's traced files as it would in the repository.
	if rel := appRelDir(p); rel != "." {
		fmt.Fprintf(&b, "WORKDIR /app/%s\n", rel)
	}
	fmt.Fprintf(&b, "CMD [\"node\", \"/app/%s\"]\n", NextLauncher)
	return b.String(), nil
}

// appRelDir is the app's directory relative to the workspace root (the
// install directory), "." when they are the same.
func appRelDir(p plan.Plan) string {
	root, install := path.Clean("/"+p.Root), path.Clean("/"+p.InstallDir)
	if root == install || !strings.HasPrefix(root, strings.TrimSuffix(install, "/")+"/") {
		return "."
	}
	return strings.TrimPrefix(strings.TrimPrefix(root, install), "/")
}

// shellJSON is a RUN's exec form running command with sh -c.
func shellJSON(command string) string {
	var b strings.Builder
	b.WriteString(`["/bin/sh", "-c", "`)
	for _, r := range command {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(`"]`)
	return b.String()
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// WrappedNextConfig is where the app's own next.config is moved while the
// build's wrapper stands in its place (only in the build pod's copy).
func WrappedNextConfig(file string) string {
	ext := path.Ext(file)
	return "next.config.ployd-user" + ext
}

// PrepareNextConfig makes appDir's Next.js config build a standalone
// server without changing what it says otherwise: the app's file is
// renamed and a wrapper of the same name (so Next.js still picks it)
// loads it and sets output: 'standalone'. Nothing is done when the config
// already says standalone. appDir is the build pod's extracted copy of
// the source, so the repository itself never changes.
func PrepareNextConfig(appDir string, n *plan.Next) (string, error) {
	if n == nil || n.Standalone {
		return "", nil
	}
	resolve := `const c = typeof base === "function" ? await base(phase, ctx) : await base;
  return { ...c, output: "standalone" };`
	if n.ConfigFile == "" {
		body := "// Written by ployd-build (WP-15): a standalone server build.\nexport default { output: \"standalone\" };\n"
		return "next.config.mjs", os.WriteFile(filepath.Join(appDir, "next.config.mjs"), []byte(body), 0o600)
	}
	user := WrappedNextConfig(n.ConfigFile)
	if err := os.Rename(filepath.Join(appDir, n.ConfigFile), filepath.Join(appDir, user)); err != nil {
		return "", fmt.Errorf("moving %s: %w", n.ConfigFile, err)
	}
	ext := path.Ext(n.ConfigFile)
	esm := ext == ".mjs" || ext == ".mts" || ext == ".ts" || (ext == ".js" && n.ModuleType == "module")
	var body string
	if esm {
		spec := "./" + user
		if ext == ".ts" || ext == ".mts" {
			spec = "./" + strings.TrimSuffix(user, ext)
		}
		body = fmt.Sprintf(`// Written by ployd-build (WP-15): the app's config (%s) with output: "standalone".
import * as userConfig from %q;
const base = userConfig.default ?? userConfig;
export default async function ployd(phase, ctx) {
  %s
}
`, n.ConfigFile, spec, resolve)
	} else {
		body = fmt.Sprintf(`// Written by ployd-build (WP-15): the app's config (%s) with output: "standalone".
const userConfig = require(%q);
const base = userConfig && userConfig.__esModule ? userConfig.default : userConfig;
module.exports = async function ployd(phase, ctx) {
  %s
};
`, n.ConfigFile, "./"+user, resolve)
	}
	return n.ConfigFile, os.WriteFile(filepath.Join(appDir, n.ConfigFile), []byte(body), 0o600)
}

// BuildNext builds a Next.js standalone image for p from srcDir (the whole
// repository) and pushes it to imageRef; the static assets (_next/static
// and public/, by URL path) are exported to assetsDir. It returns the
// image digest.
func (b *BuildKit) BuildNext(ctx context.Context, p plan.Plan, srcDir, imageRef, assetsDir string) (string, error) {
	if p.Workload != plan.WorkloadNodeServer || p.Next == nil {
		return "", errors.New("image: not a Next.js server plan")
	}
	if imageRef == "" {
		return "", errors.New("image: no image reference to push to")
	}
	secrets := map[string]string{}
	for k, v := range b.Secrets {
		secrets[k] = v
	}
	names := Names(secrets)
	df, err := NextDockerfile(p, names, b.CacheKey, !b.NoPreload)
	if err != nil {
		return "", err
	}
	work := b.WorkDir
	if work == "" {
		work = filepath.Join(srcDir, "..", "next-image")
	}
	if err := os.MkdirAll(work, 0o750); err != nil {
		return "", err
	}
	preloadDir := ""
	if !b.NoPreload {
		// InstallPreload writes under <dir>/.ployd/functions; the named
		// context is that directory itself.
		if err := InstallPreload(work); err != nil {
			return "", err
		}
		preloadDir = filepath.Join(work, filepath.FromSlash(PreloadDir))
	}
	if err := os.WriteFile(filepath.Join(work, NextDockerfileName), []byte(df), 0o600); err != nil {
		return "", err
	}
	run := b.Run
	if run == nil {
		run = execRun
	}
	out := b.Out
	if out == nil {
		out = io.Discard
	}
	procEnv := append(append([]string{}, b.BaseEnv...), envList(secrets)...)
	if err := b.waitForBuildKit(ctx, run, procEnv); err != nil {
		return "", err
	}
	o := NextBuildOptions{Addr: def(b.Addr, DefaultAddr), Context: srcDir, WorkDir: work, ImageRef: imageRef,
		Names: names, Insecure: b.Insecure, AssetsDir: assetsDir, SecretsHash: SecretsHash(secrets), PreloadDir: preloadDir}
	if err := run(ctx, Cmd{Name: def(b.Buildctl, "buildctl"), Args: NextBuildctlArgs(o, "assets"), Env: procEnv, Dir: work, Out: out}); err != nil {
		return "", fmt.Errorf("next build failed: %w", err)
	}
	if err := run(ctx, Cmd{Name: def(b.Buildctl, "buildctl"), Args: NextBuildctlArgs(o, "runtime"), Env: procEnv, Dir: work, Out: out}); err != nil {
		return "", fmt.Errorf("image build failed: %w", err)
	}
	return ReadDigest(filepath.Join(work, MetadataFile))
}

// NextBuildOptions are the two buildctl runs of a Next.js build.
type NextBuildOptions struct {
	Addr, Context, WorkDir, ImageRef, AssetsDir, SecretsHash string
	// PreloadDir is the directory of the preload's files, given to the
	// Dockerfile as the named context NextPreloadContext ("" for none).
	PreloadDir string
	Names      []string
	Insecure   bool
}

// NextBuildctlArgs are buildctl's arguments for one target of the
// generated Dockerfile: "assets" exports to AssetsDir, "runtime" pushes
// the image.
func NextBuildctlArgs(o NextBuildOptions, target string) []string {
	args := []string{"--addr", o.Addr, "build", "--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + o.Context, "--local", "dockerfile=" + o.WorkDir,
		"--opt", "filename=" + NextDockerfileName, "--opt", "target=" + target}
	if o.PreloadDir != "" {
		args = append(args, "--local", NextPreloadContext+"="+o.PreloadDir,
			"--opt", "context:"+NextPreloadContext+"=local:"+NextPreloadContext)
	}
	if o.SecretsHash != "" {
		// A changed value rebuilds (secret mounts are not part of the
		// cache key on their own).
		args = append(args, "--opt", "build-arg:PLOYD_SECRETS_HASH="+o.SecretsHash)
	}
	if target == "assets" {
		args = append(args, "--output", "type=local,dest="+o.AssetsDir)
	} else {
		out := "type=image,name=" + o.ImageRef + ",push=true,oci-mediatypes=true,compression=zstd"
		if o.Insecure {
			out += ",registry.insecure=true"
		}
		args = append(args, "--output", out, "--metadata-file", filepath.Join(o.WorkDir, MetadataFile))
	}
	names := append([]string{}, o.Names...)
	sort.Strings(names)
	for _, n := range names {
		args = append(args, "--secret", "id="+n+",env="+n)
	}
	return args
}
