// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package plan turns a source tree and its ployd.toml into a build plan:
// framework, workload, package manager, install and build commands, output
// directory, Node.js version and the SPA serving rules handed to
// ployd-sync. The scheduler resolves it from the tarball (it is part of the
// build key and of the release's resolved config); the in-pod driver runs
// it, and resolves it itself when started without one.
//
// Detection is minimal for Phase 1: the SPA path (Vite and other static
// frameworks) and Node.js servers (Express and other generic Node apps,
// WP-13), whose image ServerImageBuilder builds (internal/build/image:
// Railpack plan + rootless BuildKit). Server frameworks are a list
// (serverFrameworks, server.go) so Next.js standalone and NestJS (WP-15)
// are added as cases there.
package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// DefaultNode is the Node.js major line used when nothing names one.
const DefaultNode = "24"

// Workloads (Release.spec.workload.type).
const (
	WorkloadSPA        = "spa"
	WorkloadNodeServer = "node-server"
	WorkloadWorker     = "worker"
	WorkloadImage      = "image"
	WorkloadManifests  = "manifests"
	WorkloadHelm       = "helm"
	WorkloadStateful   = "stateful"
)

// IsServerImage says whether a workload runs an image the build pod makes
// (node-server, worker and stateful; a stateful release of an [image] project
// is made by none, see Plan.Image).
func IsServerImage(workload string) bool {
	return workload == WorkloadNodeServer || workload == WorkloadWorker || workload == WorkloadStateful
}

// Files is a read-only view of a source tree, by repo-relative "/" paths.
type Files interface {
	Has(p string) bool
	Read(p string) ([]byte, error)
}

// Dir is Files over a directory on disk.
type Dir string

// Has reports whether p exists under the directory.
func (d Dir) Has(p string) bool {
	_, err := os.Lstat(filepath.Join(string(d), filepath.FromSlash(p)))
	return err == nil
}

// Read reads p under the directory.
func (d Dir) Read(p string) ([]byte, error) {
	if !filepath.IsLocal(filepath.FromSlash(p)) {
		return nil, fs.ErrNotExist
	}
	return os.ReadFile(filepath.Join(string(d), filepath.FromSlash(p)))
}

// Project is what the project's settings say (any field may be empty).
type Project struct {
	Root        string // the project's root directory setting
	Framework   string
	NodeVersion string
}

// Plan is a resolved build. It is JSON so the scheduler can hand it to the
// build pod and store it on the release.
type Plan struct {
	// Root is the app directory inside the repo ("." for the repo root).
	Root string `json:"root"`
	// Watch is ployd.toml [build] watch: repo-root globs whose files count
	// towards the build key like the workspace dependencies do.
	Watch     []string `json:"watch,omitempty"`
	Framework string   `json:"framework"`
	Workload  string   `json:"workload"`
	// PackageManager is npm, pnpm, yarn, bun or none (no package.json).
	PackageManager string `json:"packageManager"`
	// InstallDir is where install runs: the directory holding the lockfile
	// (the workspace root for monorepos).
	InstallDir string `json:"installDir"`
	Install    string `json:"install,omitempty"`
	Build      string `json:"build,omitempty"`
	// Output is the SPA output directory, relative to Root.
	Output string `json:"output"`
	// Node is the Node.js major line (NodeLines); NodeRequest is what named
	// it (NodeNotes turns it into build log warnings).
	Node        string      `json:"node"`
	NodeRequest NodeRequest `json:"nodeRequest"`
	// Sync is ployd-sync's --config: routes, headers, redirects, fallback
	// and publicEnv (manifest.schema.json field names).
	Sync map[string]any `json:"sync"`
	// Server is set for node-server workloads: how the image starts and
	// is probed (ployd.toml [server] over the framework's defaults).
	Server *Server `json:"server,omitempty"`
	// Worker is set for worker workloads (its image is built like a
	// node-server's, from Server).
	Worker *Worker `json:"worker,omitempty"`
	// Image is set for image workloads, and stateful ones with [image]:
	// nothing is built.
	Image *Image `json:"image,omitempty"`
	// Manifests and Helm are set for those workloads: the build renders a
	// bundle of Kubernetes objects.
	Manifests *Manifests `json:"manifests,omitempty"`
	Helm      *Helm      `json:"helm,omitempty"`
	// Stateful is set for stateful workloads (a volume per replica).
	Stateful *Stateful `json:"stateful,omitempty"`
	// Sidecars are ployd.toml's [[sidecars]], on any workload with a pod.
	Sidecars []Sidecar `json:"sidecars,omitempty"`
	// Next is set for Next.js apps (WP-15).
	Next *Next `json:"next,omitempty"`
	// Jobs are ployd.toml's [[jobs]] (jobs.go), imported by ployd-api from
	// the production release's resolved config.
	Jobs []Job `json:"jobs,omitempty"`
	// Deploy is ployd.toml [deploy] (the pre-deploy command, WP-30).
	Deploy *Deploy `json:"deploy,omitempty"`
}

// ErrNotImplemented is returned for builds Phase 1 cannot do yet.
var ErrNotImplemented = errors.New("not implemented")

// ServerImageBuilder builds a container image for server workloads and
// pushes it to imageRef (a repository:tag); it returns the pushed
// manifest's digest ("sha256:..."). internal/build/image.BuildKit is the
// implementation (Railpack plan + rootless BuildKit in the build pod).
type ServerImageBuilder interface {
	BuildImage(ctx context.Context, p Plan, srcDir string, imageRef string) (digest string, err error)
}

// NotImplementedServerBuilder refuses every server build (a builder
// without BuildKit).
type NotImplementedServerBuilder struct{}

// BuildImage always fails with ErrNotImplemented.
func (NotImplementedServerBuilder) BuildImage(context.Context, Plan, string, string) (string, error) {
	return "", fmt.Errorf("server image builds are %w in this builder", ErrNotImplemented)
}

// tomlFile is the subset of ployd.toml (contracts/ployd.schema.json) the
// builder reads.
type tomlFile struct {
	Build struct {
		Framework string   `toml:"framework"`
		Root      string   `toml:"root"`
		Watch     []string `toml:"watch"`
		Install   string   `toml:"install"`
		Command   string   `toml:"command"`
		Output    string   `toml:"output"`
		Node      string   `toml:"node"`
	} `toml:"build"`
	SPA struct {
		Fallback any `toml:"fallback"`
	} `toml:"spa"`
	Routes []struct {
		Source      string `toml:"source" json:"source"`
		Destination string `toml:"destination" json:"destination"`
	} `toml:"routes"`
	Redirects []struct {
		Source      string `toml:"source"`
		Destination string `toml:"destination"`
		Status      int    `toml:"status"`
	} `toml:"redirects"`
	Headers []struct {
		Source string            `toml:"source"`
		Cache  string            `toml:"cache"`
		Values map[string]string `toml:"values"`
	} `toml:"headers"`
	Server tomlServer  `toml:"server"`
	Worker *tomlWorker `toml:"worker"`
	Image  *tomlImage  `toml:"image"`
	// Stateful and Sidecars are modifiers (stateful.go).
	Stateful *tomlStateful `toml:"stateful"`
	Sidecars []tomlSidecar `toml:"sidecars"`
	// [manifests] and [helm] (WP-29): render Kubernetes YAML, Kustomize or
	// a Helm chart into a bundle the operator applies.
	Manifests *tomlManifests `toml:"manifests"`
	Helm      *tomlHelm      `toml:"helm"`
	Jobs      []Job          `toml:"jobs"`
	Deploy    tomlDeploy     `toml:"deploy"`
}

type packageJSON struct {
	Scripts         map[string]string `json:"scripts"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
	Engines         struct {
		Node string `json:"node"`
	} `json:"engines"`
	PackageManager string `json:"packageManager"`
	Type           string `json:"type"`
}

func (p packageJSON) has(dep string) bool {
	_, a := p.Dependencies[dep]
	_, b := p.DevDependencies[dep]
	return a || b
}

func join(dir, p string) string { return path.Clean(path.Join(dir, p)) }

func cleanRoot(r string) (string, error) {
	r = strings.TrimPrefix(strings.TrimSpace(r), "./")
	if r == "" {
		return ".", nil
	}
	c := path.Clean(r)
	if path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("plan: root %q leaves the repository", r)
	}
	return c, nil
}

// Resolve builds the plan for files. ployd.toml is read from the project
// root (the setting), whose [build] root may move it further.
func Resolve(files Files, proj Project) (Plan, error) {
	var cfg tomlFile
	p, err := resolve(files, proj, &cfg)
	if err != nil {
		return Plan{}, err
	}
	if cfg.Stateful != nil {
		if err := resolveStateful(&p, *cfg.Stateful); err != nil {
			return Plan{}, err
		}
	}
	if err := resolveSidecars(&p, cfg.Sidecars); err != nil {
		return Plan{}, err
	}
	return p, nil
}

func resolve(files Files, proj Project, cfg *tomlFile) (Plan, error) {
	root, err := cleanRoot(proj.Root)
	if err != nil {
		return Plan{}, err
	}
	if b, err := files.Read(join(root, "ployd.toml")); err == nil {
		if _, err := toml.Decode(string(b), cfg); err != nil {
			return Plan{}, fmt.Errorf("plan: ployd.toml: %w", err)
		}
		if cfg.Build.Root != "" {
			if root, err = cleanRoot(path.Join(root, cfg.Build.Root)); err != nil {
				return Plan{}, err
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Plan{}, err
	}
	p := Plan{Root: root, Watch: cfg.Build.Watch}
	if cfg.Worker != nil && (cfg.Image != nil || cfg.Stateful != nil) {
		return Plan{}, errors.New("plan: ployd.toml has both [worker] and [image] or [stateful]: a project is one workload")
	}
	n := 0
	for _, set := range []bool{cfg.Worker != nil, cfg.Image != nil, cfg.Manifests != nil, cfg.Helm != nil} {
		if set {
			n++
		}
	}
	if n > 1 {
		return Plan{}, errors.New("plan: ployd.toml has more than one of [worker], [image], [manifests] and [helm]: a project is one workload")
	}
	if cfg.Manifests != nil || cfg.Helm != nil {
		return resolveBundle(p, *cfg)
	}
	if cfg.Image != nil {
		return resolveImage(p, *cfg)
	}

	var pkg packageJSON
	hasPkg := false
	if b, err := files.Read(join(root, "package.json")); err == nil {
		if err := json.Unmarshal(b, &pkg); err != nil {
			return Plan{}, fmt.Errorf("plan: package.json: %w", err)
		}
		hasPkg = true
	}

	p.Framework = firstNonEmpty(cfg.Build.Framework, proj.Framework, detectFramework(hasPkg, pkg))
	p.Workload = WorkloadSPA
	if cfg.Worker != nil {
		if !hasPkg {
			return Plan{}, errors.New("plan: [worker] needs a package.json (workers are built like Node servers)")
		}
		if err := resolveWorker(&p, *cfg.Worker, cfg.Server, cfg.Build.Framework); err != nil {
			return Plan{}, err
		}
		p.Server.InstallCommand = cfg.Build.Install
		p.Server.BuildCommand = cfg.Build.Command
	} else if p.Framework == "nextjs" {
		p.Next = readNext(files, root, pkg)
	}
	if sf, ok := serverFramework(p.Framework); ok && cfg.Worker == nil && (p.Next == nil || !p.Next.Export) {
		p.Workload = WorkloadNodeServer
		if p.Server, err = resolveServer(sf, cfg.Server, pkg); err != nil {
			return Plan{}, err
		}
		p.Server.InstallCommand = cfg.Build.Install
		p.Server.BuildCommand = cfg.Build.Command
		p.Server.Builder = BuilderRailpack
		if p.Next != nil {
			p.Server.Builder = BuilderNextStandalone
		}
		// The gateway's route timeout: ployd.toml [server] route_timeout,
		// else the largest maxDuration the routes export (WP-15).
		if cfg.Server.RouteTimeout == "" {
			if d := MaxDuration(files, root); d > 0 {
				p.Server.RouteTimeoutSeconds = int32(min(d, 24*3600)) //nolint:gosec // bounded
			}
		}
	}

	p.PackageManager, p.InstallDir = detectPackageManager(files, root, hasPkg, pkg)
	p.Install = cfg.Build.Install
	if p.Install == "" {
		p.Install = installCommand(files, p.PackageManager, p.InstallDir)
	}
	p.Build = cfg.Build.Command
	if p.Build == "" && hasPkg && pkg.Scripts["build"] != "" {
		p.Build = runScript(p.PackageManager, "build")
	}
	p.Output = cfg.Build.Output
	if p.Output == "" {
		p.Output = defaultOutput(p.Framework, hasPkg)
	}
	if o := path.Clean(p.Output); path.IsAbs(o) || o == ".." || strings.HasPrefix(o, "../") {
		return Plan{}, fmt.Errorf("plan: output %q leaves the project root", p.Output)
	}
	p.Node, p.NodeRequest = selectNode(files, cfg.Build.Node, proj.NodeVersion, pkg.Engines.Node, root, p.InstallDir)

	p.Sync, err = syncConfig(*cfg)
	if err != nil {
		return Plan{}, err
	}
	if p.Jobs, err = resolveJobs(cfg.Jobs); err != nil {
		return Plan{}, err
	}
	if p.Deploy, err = resolveDeploy(cfg.Deploy, p.Workload); err != nil {
		return Plan{}, err
	}
	return p, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func detectFramework(hasPkg bool, pkg packageJSON) string {
	if !hasPkg {
		return "static"
	}
	// Server frameworks that win over everything (Next.js, NestJS).
	for _, sf := range serverFrameworks {
		if sf.First && sf.Detect(pkg) {
			return sf.Name
		}
	}
	switch {
	case pkg.has("astro"):
		return "astro"
	case pkg.has("@angular/core"):
		return "angular"
	case pkg.has("react-scripts"):
		return "create-react-app"
	case pkg.has("@sveltejs/kit") || pkg.has("svelte"):
		if pkg.has("vite") && !pkg.has("@sveltejs/kit") {
			return "vite"
		}
		return "svelte"
	case pkg.has("vite"):
		return "vite"
	case pkg.has("vue") || pkg.has("@vue/cli-service"):
		return "vue"
	}
	// Then generic Node servers (Express and the like) after the SPA
	// frameworks, so a Vite app with an Express dev server stays an SPA.
	for _, sf := range serverFrameworks {
		if !sf.First && sf.Detect(pkg) {
			return sf.Name
		}
	}
	return "static"
}

func defaultOutput(framework string, hasPkg bool) string {
	switch framework {
	case "create-react-app", "svelte":
		return "build"
	case "static":
		if !hasPkg {
			return "."
		}
		return "dist"
	case "nextjs":
		return "out" // output: 'export'
	}
	return "dist" // vite, vue, astro, angular (projects usually set it)
}

// detectPackageManager looks for a lockfile in the project root, then in
// each parent up to the repo root (workspaces keep one there).
func detectPackageManager(files Files, root string, hasPkg bool, pkg packageJSON) (string, string) {
	if !hasPkg {
		return "none", root
	}
	locks := []struct{ file, pm string }{
		{"pnpm-lock.yaml", "pnpm"}, {"yarn.lock", "yarn"}, {"bun.lock", "bun"}, {"bun.lockb", "bun"},
		{"package-lock.json", "npm"},
	}
	for dir := root; ; dir = path.Dir(dir) {
		for _, l := range locks {
			if files.Has(join(dir, l.file)) {
				return l.pm, dir
			}
		}
		if dir == "." {
			break
		}
	}
	if pm, _, ok := strings.Cut(pkg.PackageManager, "@"); ok && pm != "" {
		return pm, root
	}
	return "npm", root
}

func installCommand(files Files, pm, dir string) string {
	switch pm {
	case "pnpm":
		return "pnpm install --frozen-lockfile"
	case "yarn":
		if files.Has(join(dir, ".yarnrc.yml")) {
			return "yarn install --immutable"
		}
		return "yarn install --frozen-lockfile"
	case "bun":
		return "bun install --frozen-lockfile"
	case "npm":
		if files.Has(join(dir, "package-lock.json")) {
			return "npm ci"
		}
		return "npm install"
	}
	return ""
}

func runScript(pm, script string) string {
	switch pm {
	case "pnpm", "yarn", "bun":
		return pm + " run " + script
	}
	return "npm run " + script
}

var headerNameRe = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// syncConfig maps ployd.toml's serving rules to ployd-sync's config (the
// manifest's field names).
func syncConfig(cfg tomlFile) (map[string]any, error) {
	out := map[string]any{}
	switch f := cfg.SPA.Fallback.(type) {
	case nil:
	case bool:
		if f {
			return nil, errors.New("plan: [spa] fallback must be a path or false")
		}
		out["fallback"] = nil
	case string:
		if !strings.HasPrefix(f, "/") {
			return nil, errors.New("plan: [spa] fallback must start with /")
		}
		out["fallback"] = f
	default:
		return nil, errors.New("plan: [spa] fallback must be a path or false")
	}
	if len(cfg.Routes) > 0 {
		routes := make([]map[string]string, 0, len(cfg.Routes))
		for _, r := range cfg.Routes {
			routes = append(routes, map[string]string{"source": r.Source, "destination": r.Destination})
		}
		out["routes"] = routes
	}
	if len(cfg.Redirects) > 0 {
		reds := make([]map[string]any, 0, len(cfg.Redirects))
		for _, r := range cfg.Redirects {
			st := r.Status
			if st == 0 {
				st = 308
			}
			reds = append(reds, map[string]any{"source": r.Source, "destination": r.Destination, "status": st})
		}
		out["redirects"] = reds
	}
	if len(cfg.Headers) > 0 {
		hs := make([]map[string]any, 0, len(cfg.Headers))
		for _, h := range cfg.Headers {
			vals := map[string]string{}
			for k, v := range h.Values {
				if !headerNameRe.MatchString(k) {
					return nil, fmt.Errorf("plan: header name %q", k)
				}
				vals[k] = v
			}
			if h.Cache != "" {
				vals["Cache-Control"] = h.Cache
			}
			hs = append(hs, map[string]any{"source": h.Source, "headers": vals})
		}
		out["headers"] = hs
	}
	return out, nil
}
