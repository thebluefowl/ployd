// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package agent is the driver that runs inside a build pod
// (cmd/ployd-build-agent): fetch the source tarball, detect, install,
// build, then ployd-sync the output to object storage. Its stdout is the
// build log; every build-time secret value is masked before it is written.
//
// Secrets reach it only as files (the per-build Secret): the source token,
// the object storage keys (given to ployd-sync alone) and one file per
// build-time env var (given to install and build as environment variables,
// never printed).
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/build/image"
	"github.com/thebluefowl/ployd/internal/build/logs"
	"github.com/thebluefowl/ployd/internal/build/plan"
)

// Config is one build. FromEnv fills it the way the build pod passes it.
type Config struct {
	BuildID   string
	ReleaseID string
	SourceURL string
	// Plan is the scheduler's resolved plan; nil resolves it here.
	Plan *plan.Plan
	// Workspace holds the source (src/) and scratch files.
	Workspace string
	// CacheDir is the project's package manager cache.
	CacheDir string
	// SecretsDir holds source/token, s3/access-key-id, s3/secret-access-key
	// and env/<NAME>.
	SecretsDir string
	S3Endpoint string
	S3Bucket   string
	S3Region   string
	// CtlDir is the volume shared with the pod's helper container
	// (RunHelper): when set, this process holds neither the source token nor
	// the object storage keys and asks the helper to fetch and to upload.
	CtlDir string
	// HelperDir is the helper's private scratch directory.
	HelperDir string
	// SyncBin is ployd-sync (default "ployd-sync" on PATH).
	SyncBin string
	// Path is PATH for the build's commands (default: the agent's own).
	Path string
	HTTP *http.Client
	// Out receives the build log (default os.Stdout).
	Out io.Writer

	// Server images (node-server workloads, WP-13).
	// ImageRef is the repository:tag to push to.
	ImageRef string
	// BuildKitAddr is the pod's BuildKit sidecar (image.DefaultAddr).
	BuildKitAddr string
	// Frontend is the Railpack frontend image (image.DefaultFrontend).
	Frontend string
	// RegistryInsecure pushes over plain HTTP (the bundled dev registry).
	RegistryInsecure bool
	// DockerConfig is a directory holding registry credentials
	// (config.json); empty means none.
	DockerConfig string
	// ResultFile receives the build's result as JSON (Result); the pod's
	// termination message, read by the scheduler. Empty writes none.
	ResultFile string
	// ImageRun replaces how railpack and buildctl are run (tests).
	ImageRun image.Runner
}

// Result is what a successful build reports through ResultFile (the
// pod's termination message: at most 4 KiB, so StaticPaths is capped).
type Result struct {
	// ImageDigest is the pushed image's digest (server builds).
	ImageDigest string `json:"imageDigest,omitempty"`
	// StaticManifest is true when the server's static assets were
	// uploaded (Next.js: manifests/<release>.json lists _next/static and
	// public/).
	StaticManifest bool `json:"staticManifest,omitempty"`
	// StaticPaths are public/'s files by URL path (the gateway sends them
	// to ployd-edge; any left out are served by the app itself).
	StaticPaths []string `json:"staticPaths,omitempty"`
}

// FromEnv reads the build pod's environment (see pods.Kube.Objects).
func FromEnv() (Config, error) {
	c := Config{
		BuildID:    os.Getenv("PLOYD_BUILD_ID"),
		ReleaseID:  os.Getenv("PLOYD_RELEASE_ID"),
		SourceURL:  os.Getenv("PLOYD_SOURCE_URL"),
		Workspace:  envOr("PLOYD_WORKSPACE", "/workspace"),
		CacheDir:   envOr("PLOYD_CACHE_DIR", "/cache"),
		SecretsDir: envOr("PLOYD_SECRETS_DIR", "/var/run/ployd"),
		S3Endpoint: os.Getenv("PLOYD_S3_ENDPOINT"),
		S3Bucket:   envOr("PLOYD_S3_BUCKET", "ployd"),
		S3Region:   envOr("PLOYD_S3_REGION", "us-east-1"),
		SyncBin:    envOr("PLOYD_SYNC_BIN", "ployd-sync"),
		CtlDir:     os.Getenv("PLOYD_CTL_DIR"),
		HelperDir:  os.Getenv("PLOYD_HELPER_DIR"),

		ImageRef:         os.Getenv("PLOYD_IMAGE_REF"),
		BuildKitAddr:     os.Getenv("PLOYD_BUILDKIT_ADDR"),
		Frontend:         os.Getenv("PLOYD_RAILPACK_FRONTEND"),
		RegistryInsecure: os.Getenv("PLOYD_REGISTRY_INSECURE") == "true",
		DockerConfig:     os.Getenv("PLOYD_DOCKER_CONFIG"),
		ResultFile:       envOr("PLOYD_RESULT_FILE", "/dev/termination-log"),
	}
	if raw := os.Getenv("PLOYD_BUILD_PLAN"); raw != "" {
		var p plan.Plan
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return c, fmt.Errorf("PLOYD_BUILD_PLAN: %w", err)
		}
		c.Plan = &p
	}
	if c.SourceURL == "" || c.ReleaseID == "" {
		return c, errors.New("PLOYD_SOURCE_URL and PLOYD_RELEASE_ID are required")
	}
	return c, nil
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func readSecret(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // our own fixed names under the secrets mount
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(b), "\r\n")
}

// buildEnv reads env/<NAME> files (Kubernetes mounts them through ..data
// symlinks; hidden entries are skipped).
func buildEnv(dir string) (map[string]string, error) {
	ents, err := os.ReadDir(filepath.Join(dir, "env"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, "env", e.Name())) //nolint:gosec // entries of the env mount
		if err != nil {
			return nil, err
		}
		out[e.Name()] = string(b)
	}
	return out, nil
}

// Run does the build. Its error is the reason the build failed.
func Run(ctx context.Context, c Config) error {
	out := c.Out
	if out == nil {
		out = os.Stdout
	}
	env, err := buildEnv(c.SecretsDir)
	if err != nil {
		return fmt.Errorf("reading build env: %w", err)
	}
	token := readSecret(c.SecretsDir, "source/token")
	s3Key := readSecret(c.SecretsDir, "s3/access-key-id")
	s3Secret := readSecret(c.SecretsDir, "s3/secret-access-key")
	secrets := []string{token, s3Secret}
	for _, v := range env {
		secrets = append(secrets, v)
	}
	w := &logs.Writer{W: out, R: logs.NewRedactor(secrets...)}
	defer func() { _ = w.Flush() }()
	say := func(format string, a ...any) { _, _ = fmt.Fprintf(w, "==> "+format+"\n", a...) }
	start := time.Now()

	say("Fetching source")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Minute}
	}
	src := filepath.Join(c.Workspace, "src")
	if c.CtlDir != "" {
		err = AskHelper(ctx, c, w, "fetch")
	} else {
		err = fetchSource(ctx, c, hc, token, src)
	}
	if err != nil {
		return err
	}

	p := c.Plan
	if p == nil {
		say("Detecting the build")
		rp, err := plan.Resolve(plan.Dir(src), plan.Project{})
		if err != nil {
			return err
		}
		p = &rp
	}
	say("Framework %s, %s, Node.js %s (%s)", p.Framework, p.PackageManager, p.Node, nodeSource(*p))
	for _, n := range plan.NodeNotes(*p, time.Now()) {
		_, _ = fmt.Fprintf(w, "warning: %s\n", n)
	}
	if p.Workload == plan.WorkloadNodeServer {
		return buildServer(ctx, c, *p, src, env, w, say, start, s3Key, s3Secret)
	}
	if p.Workload != plan.WorkloadSPA {
		return fmt.Errorf("workload %q is not supported", p.Workload)
	}

	cmdEnv := commandEnv(c, env)
	if p.Install != "" {
		say("Installing dependencies: %s", p.Install)
		if err := run(ctx, w, filepath.Join(src, p.InstallDir), p.Install, cmdEnv); err != nil {
			return fmt.Errorf("install failed: %w", err)
		}
	}
	if p.Build != "" {
		say("Building: %s", p.Build)
		if err := run(ctx, w, filepath.Join(src, p.Root), p.Build, cmdEnv); err != nil {
			return fmt.Errorf("build failed: %w", err)
		}
	}
	outDir := filepath.Join(src, p.Root, p.Output)
	if fi, err := os.Stat(outDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("output directory %q was not produced (set [build] output in ployd.toml)", filepath.Join(p.Root, p.Output))
	}

	say("Uploading %s", filepath.Join(p.Root, p.Output))
	if c.CtlDir != "" {
		err = AskHelper(ctx, c, w, "upload")
	} else {
		err = upload(ctx, c, w, outDir, p.Sync, s3Key, s3Secret)
	}
	if err != nil {
		return err
	}
	say("Build finished in %s", time.Since(start).Round(100*time.Millisecond))
	return nil
}

// upload runs ployd-sync over dir for the release: it writes the blobs
// and manifests/<release>.json.
func upload(ctx context.Context, c Config, w io.Writer, dir string, syncConfig map[string]any, s3Key, s3Secret string) error {
	scratch := defaultStr(c.HelperDir, c.Workspace)
	syncCfg := filepath.Join(scratch, "sync-config.json")
	cfg, err := json.Marshal(syncConfig)
	if err != nil {
		return err
	}
	if err := os.WriteFile(syncCfg, cfg, 0o600); err != nil {
		return err
	}
	args := []string{"--dir", dir, "--release", c.ReleaseID, "--bucket", c.S3Bucket, "--region", c.S3Region,
		"--config", syncCfg}
	if c.S3Endpoint != "" {
		args = append(args, "--endpoint", c.S3Endpoint)
	}
	sync := exec.CommandContext(ctx, defaultStr(c.SyncBin, "ployd-sync"), args...) //nolint:gosec // the image's ployd-sync
	sync.Dir = c.Workspace
	// Only ployd-sync gets the object storage keys, and not the build env.
	sync.Env = []string{"PATH=" + pathOf(c), "HOME=" + filepath.Join(scratch, "home"),
		"AWS_ACCESS_KEY_ID=" + s3Key, "AWS_SECRET_ACCESS_KEY=" + s3Secret, "AWS_REGION=" + c.S3Region}
	sync.Stdout, sync.Stderr = w, w
	ownGroup(sync)
	if err := sync.Run(); err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	return nil
}

// buildServer builds and pushes the image (Railpack + the pod's BuildKit)
// and reports its digest in the result file.
func buildServer(ctx context.Context, c Config, p plan.Plan, src string, env map[string]string, w io.Writer,
	say func(string, ...any), start time.Time, s3Key, s3Secret string) error {
	if c.ImageRef == "" {
		return errors.New("no image reference (PLOYD_IMAGE_REF) for a server build")
	}
	flavor := ""
	if p.Server != nil {
		flavor = p.Server.Flavor
	}
	say("Building the %s server image with Railpack %s and BuildKit", firstOf(flavor, p.Framework), image.RailpackVersion)
	home := filepath.Join(c.Workspace, "home")
	_ = os.MkdirAll(home, 0o750)
	base := []string{"PATH=" + pathOf(c), "HOME=" + home, "TMPDIR=" + os.TempDir(), "DO_NOT_TRACK=1"}
	if c.DockerConfig != "" {
		base = append(base, "DOCKER_CONFIG="+c.DockerConfig)
	}
	b := &image.BuildKit{Addr: c.BuildKitAddr, Frontend: c.Frontend, Secrets: env, CacheKey: cacheKey(c),
		Insecure: c.RegistryInsecure, WorkDir: filepath.Join(c.Workspace, "railpack"), BaseEnv: base, Out: w, Run: c.ImageRun}
	res := Result{}
	var digest string
	var err error
	if p.Server != nil && p.Server.Builder == plan.BuilderNextStandalone {
		digest, res, err = buildNext(ctx, c, p, src, b, w, say, s3Key, s3Secret)
	} else {
		digest, err = b.BuildImage(ctx, p, src, c.ImageRef)
	}
	if err != nil {
		return err
	}
	if !image.ValidDigest(digest) {
		return fmt.Errorf("the image build returned no digest (%q)", digest)
	}
	say("Pushed %s (%s)", c.ImageRef, digest)
	res.ImageDigest = digest
	if c.ResultFile != "" {
		res, err := json.Marshal(res)
		if err != nil {
			return err
		}
		if err := os.WriteFile(c.ResultFile, res, 0o600); err != nil {
			return fmt.Errorf("writing the build result: %w", err)
		}
	}
	say("Build finished in %s", time.Since(start).Round(100*time.Millisecond))
	return nil
}

// cacheKey isolates BuildKit's mount caches per project: the cache volume
// is the project's already, the key keeps a shared BuildKit honest too.
func cacheKey(c Config) string {
	if v := os.Getenv("PLOYD_PROJECT_ID"); v != "" {
		return v
	}
	return c.BuildID
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func defaultStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func pathOf(c Config) string {
	if c.Path != "" {
		return c.Path
	}
	return os.Getenv("PATH")
}

// commandEnv is the environment of install and build: no inherited
// variables beyond PATH, the cache locations, CI=1 and the build env.
func commandEnv(c Config, env map[string]string) []string {
	home := filepath.Join(c.Workspace, "home")
	_ = os.MkdirAll(home, 0o750)
	cache := c.CacheDir
	vars := map[string]string{
		"PATH": pathOf(c), "HOME": home, "CI": "1", "PLOYD": "1",
		"PLOYD_BUILD_ID": c.BuildID, "PLOYD_RELEASE_ID": c.ReleaseID,
		// Package manager caches live on the project's cache volume.
		"npm_config_cache":                filepath.Join(cache, "npm"),
		"npm_config_store_dir":            filepath.Join(cache, "pnpm-store"),
		"npm_config_update_notifier":      "false",
		"npm_config_fund":                 "false",
		"npm_config_audit":                "false",
		"YARN_CACHE_FOLDER":               filepath.Join(cache, "yarn"),
		"BUN_INSTALL_CACHE_DIR":           filepath.Join(cache, "bun"),
		"COREPACK_HOME":                   filepath.Join(cache, "corepack"),
		"COREPACK_ENABLE_DOWNLOAD_PROMPT": "0",
		"XDG_CACHE_HOME":                  filepath.Join(cache, "xdg"),
		"DO_NOT_TRACK":                    "1",
	}
	for k, v := range env { // build-time env wins over the defaults
		vars[k] = v
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+vars[k])
	}
	return out
}

func run(ctx context.Context, w io.Writer, dir, command string, env []string) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", command) //nolint:gosec // running the project's build is the point; the pod is the sandbox
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = w, w
	ownGroup(cmd)
	return cmd.Run()
}

func nodeSource(p plan.Plan) string {
	r := p.NodeRequest
	switch {
	case r.Source == "" || r.Source == "default":
		return "the default line"
	case r.Value != "":
		return fmt.Sprintf("from %s %q", r.Source, r.Value)
	}
	return "from " + r.Source
}
