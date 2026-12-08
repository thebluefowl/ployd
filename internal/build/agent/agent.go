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

	"github.com/thebluefowl/ployd/internal/build/logs"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/source"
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
	// SyncBin is ployd-sync (default "ployd-sync" on PATH).
	SyncBin string
	// Path is PATH for the build's commands (default: the agent's own).
	Path string
	HTTP *http.Client
	// Out receives the build log (default os.Stdout).
	Out io.Writer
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
	body, err := source.FetchURL(ctx, hc, c.SourceURL, token)
	if err != nil {
		return err
	}
	src := filepath.Join(c.Workspace, "src")
	err = source.Extract(body, src)
	_ = body.Close()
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
	say("Framework %s, %s, Node.js %s (%s)", p.Framework, p.PackageManager, p.Node, nodeVersion(ctx))
	if p.Workload != plan.WorkloadSPA {
		_, err := plan.NotImplementedServerBuilder{}.BuildImage(ctx, *p, src, "")
		return err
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
	syncCfg := filepath.Join(c.Workspace, "sync-config.json")
	cfg, err := json.Marshal(p.Sync)
	if err != nil {
		return err
	}
	if err := os.WriteFile(syncCfg, cfg, 0o600); err != nil {
		return err
	}
	args := []string{"--dir", outDir, "--release", c.ReleaseID, "--bucket", c.S3Bucket, "--region", c.S3Region,
		"--config", syncCfg}
	if c.S3Endpoint != "" {
		args = append(args, "--endpoint", c.S3Endpoint)
	}
	sync := exec.CommandContext(ctx, defaultStr(c.SyncBin, "ployd-sync"), args...) //nolint:gosec // the image's ployd-sync
	sync.Dir = c.Workspace
	// Only ployd-sync gets the object storage keys, and not the build env.
	sync.Env = []string{"PATH=" + pathOf(c), "HOME=" + filepath.Join(c.Workspace, "home"),
		"AWS_ACCESS_KEY_ID=" + s3Key, "AWS_SECRET_ACCESS_KEY=" + s3Secret, "AWS_REGION=" + c.S3Region}
	sync.Stdout, sync.Stderr = w, w
	ownGroup(sync)
	if err := sync.Run(); err != nil {
		return fmt.Errorf("upload failed: %w", err)
	}
	say("Build finished in %s", time.Since(start).Round(100*time.Millisecond))
	return nil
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

func nodeVersion(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "node", "--version").Output()
	if err != nil {
		return "node not found"
	}
	return strings.TrimSpace(string(b))
}
