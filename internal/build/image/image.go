// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package image builds node-server images inside the build pod (WP-13):
// `railpack prepare` writes a build plan (no Dockerfile), then `buildctl`
// has the pod's rootless BuildKit sidecar build it with the Railpack
// frontend and push it to the registry, and the pushed manifest's digest
// is read back from buildctl's metadata file.
//
// Build-time env vars reach the build only as BuildKit secret mounts: their
// names are on the command lines, their values only in the two processes'
// environments (`railpack prepare --env NAME` and `buildctl --secret
// id=NAME,env=NAME` both read the value from there). So no value is in an
// argument, in the Railpack plan (names only), in an image layer or in the
// image history; the build log is masked as for SPAs.
package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/thebluefowl/ployd/internal/build/plan"
)

// Pinned versions. The frontend must match the railpack binary in the
// builder image (build/builder.Dockerfile, RAILPACK_VERSION).
const (
	RailpackVersion = "v0.46.0"
	DefaultFrontend = "ghcr.io/railwayapp/railpack-frontend:" + RailpackVersion
	// DefaultAddr is where the pod's BuildKit sidecar listens (pods.go).
	DefaultAddr = "unix:///run/buildkit/buildkitd.sock"
)

// Runner runs one command; tests replace it.
type Runner func(ctx context.Context, c Cmd) error

// Cmd is one command the builder runs.
type Cmd struct {
	Name string
	Args []string
	Env  []string
	Dir  string
	Out  io.Writer
}

// BuildKit is plan.ServerImageBuilder on Railpack and BuildKit.
type BuildKit struct {
	// Addr is buildkitd's address (DefaultAddr).
	Addr string
	// Railpack and Buildctl are the binaries (default on PATH).
	Railpack string
	Buildctl string
	// Frontend is the Railpack BuildKit frontend image (DefaultFrontend).
	Frontend string
	// Secrets are the build-time env vars, by name.
	Secrets map[string]string
	// CacheKey isolates BuildKit mount caches (the project id).
	CacheKey string
	// Insecure pushes over plain HTTP (the bundled dev registry).
	Insecure bool
	// WorkDir holds the plan, info and metadata files.
	WorkDir string
	// NoPreload leaves the @ployd/functions preload out of the image
	// (preload.go); by default every server image carries it.
	NoPreload bool
	// BaseEnv is the commands' environment besides the secrets (PATH,
	// HOME, DOCKER_CONFIG for registry credentials).
	BaseEnv []string
	Out     io.Writer
	Run     Runner
}

var _ plan.ServerImageBuilder = (*BuildKit)(nil)

// Files the builder writes in WorkDir.
const (
	PlanFile     = "railpack-plan.json"
	InfoFile     = "railpack-info.json"
	MetadataFile = "buildctl-metadata.json"
)

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Env is the env vars Railpack plans with: the build-time secrets plus
// Railpack's own settings from the plan (Node.js line, install command).
// Every name becomes a secret in the Railpack plan, so every one is
// mounted as a BuildKit secret.
func Env(p plan.Plan, secrets map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range secrets {
		out[k] = v
	}
	if p.Node != "" {
		out["RAILPACK_NODE_VERSION"] = p.Node
	}
	if p.Server != nil && p.Server.InstallCommand != "" {
		out["RAILPACK_INSTALL_CMD"] = p.Server.InstallCommand
	}
	return out
}

// Names are env's names, sorted.
func Names(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k := range env {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// SecretsHash invalidates cached layers when a value changes (Railpack's
// secrets-hash build arg; it is only ever a mount, never a layer).
func SecretsHash(env map[string]string) string {
	h := sha256.New()
	for _, k := range Names(env) {
		fmt.Fprintf(h, "%s=%s\n", k, env[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PrepareArgs are `railpack prepare`'s arguments: names only, values
// come from the environment.
func PrepareArgs(p plan.Plan, context, workDir string, names []string) []string {
	args := []string{"prepare", context, "--plan-out", filepath.Join(workDir, PlanFile),
		"--info-out", filepath.Join(workDir, InfoFile), "--error-missing-start"}
	if p.Server != nil {
		if p.Server.BuildCommand != "" {
			args = append(args, "--build-cmd", p.Server.BuildCommand)
		}
		if p.Server.Start != "" {
			args = append(args, "--start-cmd", p.Server.Start)
		}
	}
	for _, n := range names {
		args = append(args, "--env", n)
	}
	return args
}

// BuildctlOptions are one buildctl build.
type BuildctlOptions struct {
	Addr, Frontend, Context, WorkDir, ImageRef, CacheKey, SecretsHash string
	Names                                                             []string
	Insecure                                                          bool
}

// BuildctlArgs are `buildctl build`'s arguments: the Railpack frontend over
// the plan in WorkDir, one secret per name read from the environment, and
// an image output pushed to ImageRef.
func BuildctlArgs(o BuildctlOptions) []string {
	out := "type=image,name=" + o.ImageRef + ",push=true,oci-mediatypes=true,compression=zstd"
	if o.Insecure {
		out += ",registry.insecure=true"
	}
	args := []string{"--addr", o.Addr, "build", "--progress", "plain",
		"--frontend", "gateway.v0", "--opt", "source=" + o.Frontend,
		"--local", "context=" + o.Context, "--local", "dockerfile=" + o.WorkDir,
		"--opt", "filename=" + PlanFile,
		"--output", out, "--metadata-file", filepath.Join(o.WorkDir, MetadataFile)}
	if o.CacheKey != "" {
		args = append(args, "--opt", "build-arg:cache-key="+o.CacheKey)
	}
	if o.SecretsHash != "" {
		args = append(args, "--opt", "build-arg:secrets-hash="+o.SecretsHash)
	}
	for _, n := range o.Names {
		args = append(args, "--secret", "id="+n+",env="+n)
	}
	return args
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidDigest reports whether d is a sha256 digest.
func ValidDigest(d string) bool { return digestRe.MatchString(d) }

// ReadDigest reads the pushed digest from buildctl's metadata file.
func ReadDigest(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // our own work file
	if err != nil {
		return "", fmt.Errorf("image: reading buildctl metadata: %w", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return "", fmt.Errorf("image: buildctl metadata: %w", err)
	}
	d, _ := m["containerimage.digest"].(string)
	if !ValidDigest(d) {
		return "", fmt.Errorf("image: buildctl metadata has no image digest (%q)", d)
	}
	return d, nil
}

// BuildImage prepares the Railpack plan for srcDir/<root>, builds it and
// pushes it to imageRef (repository:tag); it returns the digest.
func (b *BuildKit) BuildImage(ctx context.Context, p plan.Plan, srcDir string, imageRef string) (string, error) {
	if p.Workload != plan.WorkloadNodeServer {
		return "", fmt.Errorf("image: %s is not a server workload", p.Workload)
	}
	if imageRef == "" {
		return "", errors.New("image: no image reference to push to")
	}
	env := Env(p, b.Secrets)
	for k := range env {
		if !envNameRe.MatchString(k) {
			return "", fmt.Errorf("image: build env name %q cannot be a BuildKit secret", k)
		}
	}
	names := Names(env)
	work := b.WorkDir
	if work == "" {
		work = filepath.Join(srcDir, "..", "railpack")
	}
	if err := os.MkdirAll(work, 0o750); err != nil {
		return "", err
	}
	context := filepath.Join(srcDir, filepath.FromSlash(p.Root))
	procEnv := append(append([]string{}, b.BaseEnv...), envList(env)...)
	run := b.Run
	if run == nil {
		run = execRun
	}
	out := b.Out
	if out == nil {
		out = io.Discard
	}
	if !b.NoPreload {
		if err := InstallPreload(context); err != nil {
			return "", err
		}
	}
	if err := run(ctx, Cmd{Name: def(b.Railpack, "railpack"), Args: PrepareArgs(p, context, work, names),
		Env: procEnv, Dir: work, Out: out}); err != nil {
		return "", fmt.Errorf("railpack prepare failed: %w", err)
	}
	if !b.NoPreload {
		if err := AddPreloadEnv(filepath.Join(work, PlanFile)); err != nil {
			return "", err
		}
	}
	if err := b.waitForBuildKit(ctx, run, procEnv); err != nil {
		return "", err
	}
	args := BuildctlArgs(BuildctlOptions{Addr: def(b.Addr, DefaultAddr), Frontend: def(b.Frontend, DefaultFrontend),
		Context: context, WorkDir: work, ImageRef: imageRef, CacheKey: b.CacheKey, SecretsHash: SecretsHash(env),
		Names: names, Insecure: b.Insecure})
	if err := run(ctx, Cmd{Name: def(b.Buildctl, "buildctl"), Args: args, Env: procEnv, Dir: work, Out: out}); err != nil {
		return "", fmt.Errorf("image build failed: %w", err)
	}
	return ReadDigest(filepath.Join(work, MetadataFile))
}

// waitForBuildKit waits (up to a minute) for the sidecar to answer.
func (b *BuildKit) waitForBuildKit(ctx context.Context, run Runner, env []string) error {
	deadline := time.Now().Add(time.Minute)
	for {
		err := run(ctx, Cmd{Name: def(b.Buildctl, "buildctl"), Args: []string{"--addr", def(b.Addr, DefaultAddr), "debug", "workers"},
			Env: env, Out: io.Discard})
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("BuildKit at %s is not answering: %w", def(b.Addr, DefaultAddr), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func envList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, k := range Names(m) {
		out = append(out, k+"="+m[k])
	}
	return out
}

func def(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func execRun(ctx context.Context, c Cmd) error {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...) //nolint:gosec // the builder image's railpack and buildctl
	cmd.Env, cmd.Dir = c.Env, c.Dir
	cmd.Stdout, cmd.Stderr = c.Out, c.Out
	return cmd.Run()
}
