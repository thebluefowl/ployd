// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Worker is how a worker runs (ployd.toml [worker]).
type Worker struct {
	// Replicas overrides the environment's replica count; 0 keeps it.
	Replicas int `json:"replicas,omitempty"`
}

// tomlWorker is ployd.toml's [worker] table: a long-running process with no
// HTTP port, built from the repo like a Node server.
type tomlWorker struct {
	Command       string `toml:"command"`
	Replicas      int    `toml:"replicas"`
	ShutdownGrace string `toml:"shutdown_grace"`
}

// MaxWorkerReplicas bounds [worker] replicas (the team quota bounds the rest).
const MaxWorkerReplicas = 1000

// resolveWorker turns [worker] into the plan: a node-server plan without a
// port (Server carries the start command, grace and builder) plus Worker.
func resolveWorker(p *Plan, t tomlWorker, srv tomlServer, framework string) error {
	if srv != (tomlServer{}) {
		return errors.New("plan: [server] is for apps with a port; a [worker] has none")
	}
	if t.Replicas < 0 || t.Replicas > MaxWorkerReplicas {
		return fmt.Errorf("plan: [worker] replicas %d is not 0-%d", t.Replicas, MaxWorkerReplicas)
	}
	sf, _ := serverFramework("node")
	// shortcut: a worker is Node-only (Railpack builds it), so the framework
	// is always "node"; other languages need an [image] project.
	p.Framework = firstNonEmpty(framework, "node")
	p.Workload = WorkloadWorker
	s, err := resolveServer(sf, tomlServer{Start: t.Command, ShutdownGrace: t.ShutdownGrace}, packageJSON{})
	if err != nil {
		return errors.New(strings.Replace(err.Error(), "[server]", "[worker]", 1))
	}
	s.Flavor, s.Builder, s.Port = "worker", BuilderRailpack, 0
	p.Server = s
	p.Worker = &Worker{Replicas: t.Replicas}
	return nil
}

// Image is a prebuilt container image (ployd.toml [image]).
type Image struct {
	// Ref is the reference as written; Digest is what the build resolved it
	// to (the scheduler fills it, so a moved tag changes the build key).
	Ref    string `json:"ref"`
	Digest string `json:"digest,omitempty"`
}

// tomlImage is ployd.toml's [image] table; the app's port, health path,
// command and grace period come from [server].
type tomlImage struct {
	Ref string `toml:"ref"`
}

var (
	// imageRefRE is host[:port]/path[:tag][@sha256:digest]. The host is
	// required: nothing is pulled from a default registry by accident.
	imageRefRE = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[0-9]+)?)/([a-z0-9][-a-z0-9._/]*)(:[A-Za-z0-9_][A-Za-z0-9._-]{0,127})?(@sha256:[0-9a-f]{64})?$`)
	// ErrBadImageRef means an [image] ref that is not an image reference.
	ErrBadImageRef = errors.New("plan: [image] ref")
)

// ImageRef is a parsed image reference.
type ImageRef struct {
	Host, Path string // registry host[:port] and repository path
	Tag        string // "" when none
	Digest     string // sha256:<64 hex>, "" when the ref is not pinned by digest
}

// Repo is host/path.
func (r ImageRef) Repo() string { return r.Host + "/" + r.Path }

// ParseImageRef parses a reference with an explicit registry host and a tag
// or a digest.
func ParseImageRef(ref string) (ImageRef, error) {
	m := imageRefRE.FindStringSubmatch(ref)
	if m == nil || !strings.ContainsAny(m[1], ".:") && m[1] != "localhost" {
		return ImageRef{}, fmt.Errorf("%w %q is not <registry-host>/<repository>[:tag][@sha256:digest]", ErrBadImageRef, ref)
	}
	r := ImageRef{Host: m[1], Path: m[4], Tag: strings.TrimPrefix(m[5], ":"), Digest: strings.TrimPrefix(m[6], "@")}
	if r.Tag == "" && r.Digest == "" {
		return ImageRef{}, fmt.Errorf("%w %q needs a tag or a digest", ErrBadImageRef, ref)
	}
	if r.Tag == "latest" && r.Digest == "" {
		return ImageRef{}, fmt.Errorf("%w %q: latest is not a version; use another tag or a digest", ErrBadImageRef, ref)
	}
	return r, nil
}

// Allowed says whether the registry allowlist (hosts, or host/path
// prefixes) admits the image. An empty list admits nothing.
func (r ImageRef) Allowed(list []string) bool {
	repo := r.Repo()
	for _, a := range list {
		a = strings.TrimSuffix(strings.TrimSpace(a), "/")
		if a != "" && (repo == a || strings.HasPrefix(repo, a+"/")) {
			return true
		}
	}
	return false
}

// resolveImage is Resolve for an [image] project: nothing is built, so the
// plan is the image, and [server] says how it runs.
func resolveImage(p Plan, cfg tomlFile) (Plan, error) {
	if _, err := ParseImageRef(cfg.Image.Ref); err != nil {
		return Plan{}, err
	}
	if cfg.Server.Start == "" && cfg.Server.Port == 0 {
		// An image has no framework to default the port from.
		cfg.Server.Port = DefaultPort
	}
	sf := ServerFramework{Name: "image", Defaults: ServerDefaults{Port: DefaultPort, ShutdownGraceSeconds: 30}}
	var err error
	if p.Server, err = resolveServer(sf, cfg.Server, packageJSON{}); err != nil {
		return Plan{}, err
	}
	p.Server.Flavor = "image"
	p.Framework, p.Workload, p.Image = "image", WorkloadImage, &Image{Ref: cfg.Image.Ref}
	p.PackageManager, p.InstallDir, p.Output, p.Node, p.Sync = "none", p.Root, ".", DefaultNode, map[string]any{}
	if p.Jobs, err = resolveJobs(cfg.Jobs); err != nil {
		return Plan{}, err
	}
	if p.Deploy, err = resolveDeploy(cfg.Deploy, p.Workload); err != nil {
		return Plan{}, err
	}
	return p, nil
}
