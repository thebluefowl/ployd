// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Expose names the Service of the bundle that takes HTTP traffic; Ployd
// creates the HTTPRoute to it.
type Expose struct {
	Service string `json:"service"`
	Port    int    `json:"port"`
}

// Manifests is how a manifests project renders (ployd.toml [manifests]).
type Manifests struct {
	// Path is the repo-relative directory: a Kustomize directory, or YAML
	// files.
	Path   string  `json:"path"`
	Expose *Expose `json:"expose,omitempty"`
	// Digest is the rendered bundle's (the scheduler fills it, so a change
	// in what the render reads from outside the tree is a new build key).
	Digest string `json:"digest,omitempty"`
}

// Helm is how a helm project renders (ployd.toml [helm]).
type Helm struct {
	// Chart is a repo-relative chart directory, or oci://<host>/<path>.
	Chart   string `json:"chart"`
	Version string `json:"version,omitempty"`
	// Values are repo-relative values files, merged in order.
	Values []string `json:"values,omitempty"`
	// Name is the Helm release name; "" means the project's slug.
	Name   string  `json:"name,omitempty"`
	Expose *Expose `json:"expose,omitempty"`
	// Digest is the rendered bundle's, as for Manifests.
	Digest string `json:"digest,omitempty"`
}

type tomlExpose struct {
	Service string `toml:"service"`
	Port    int    `toml:"port"`
}

type tomlManifests struct {
	Path   string      `toml:"path"`
	Expose *tomlExpose `toml:"expose"`
}

type tomlHelm struct {
	Chart   string      `toml:"chart"`
	Version string      `toml:"version"`
	Values  []string    `toml:"values"`
	Name    string      `toml:"name"`
	Expose  *tomlExpose `toml:"expose"`
}

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	versionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	// ChartRefRE is oci://<host[:port]>/<repository path>.
	chartRefRE = regexp.MustCompile(`^oci://([a-z0-9]([-a-z0-9.]*[a-z0-9])?(:[0-9]+)?)/([a-z0-9][-a-z0-9._/]*)$`)
)

// ChartRef is a parsed oci:// chart reference.
type ChartRef struct{ Host, Path string }

// ParseChartRef parses oci://<host>/<path>.
func ParseChartRef(ref string) (ChartRef, error) {
	m := chartRefRE.FindStringSubmatch(ref)
	if m == nil {
		return ChartRef{}, fmt.Errorf("plan: [helm] chart %q is not oci://<registry-host>/<repository>", ref)
	}
	return ChartRef{Host: m[1], Path: m[4]}, nil
}

// Allowed says whether the chart registry allowlist (hosts, or host/path
// prefixes) admits the chart. An empty list admits nothing.
func (r ChartRef) Allowed(list []string) bool {
	return ImageRef{Host: r.Host, Path: r.Path}.Allowed(list)
}

// repoPath makes a ployd.toml path (relative to the project root) a clean
// repo-relative one that stays inside the repository.
func repoPath(root, what, p string) (string, error) {
	c := path.Clean(strings.TrimPrefix(strings.TrimSpace(p), "./"))
	if p == "" {
		c = "."
	}
	if path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") || strings.Contains(c, `\`) {
		return "", fmt.Errorf("plan: %s %q leaves the repository", what, p)
	}
	return join(root, c), nil
}

func resolveExpose(what string, t *tomlExpose) (*Expose, error) {
	if t == nil {
		return nil, nil
	}
	if !nameRE.MatchString(t.Service) || len(t.Service) > 63 || t.Port < 1 || t.Port > 65535 {
		return nil, fmt.Errorf("plan: %s expose needs a service name and a port 1-65535", what)
	}
	return &Expose{Service: t.Service, Port: t.Port}, nil
}

// resolveBundle is Resolve for a [manifests] or [helm] project: the build
// renders the bundle, so the plan is where to render it from.
func resolveBundle(p Plan, cfg tomlFile) (Plan, error) {
	if cfg.Server != (tomlServer{}) || len(cfg.Jobs) > 0 {
		return Plan{}, errors.New("plan: [server] and [[jobs]] need an image; a manifests or helm project names its own workloads")
	}
	var err error
	switch {
	case cfg.Manifests != nil:
		m := Manifests{}
		if m.Path, err = repoPath(p.Root, "[manifests] path", cfg.Manifests.Path); err != nil {
			return Plan{}, err
		}
		if m.Expose, err = resolveExpose("[manifests]", cfg.Manifests.Expose); err != nil {
			return Plan{}, err
		}
		p.Framework, p.Workload, p.Manifests = "manifests", WorkloadManifests, &m
	default:
		t := cfg.Helm
		h := Helm{Chart: t.Chart, Version: t.Version, Name: t.Name}
		if h.Name != "" && (!nameRE.MatchString(h.Name) || len(h.Name) > 53) {
			return Plan{}, fmt.Errorf("plan: [helm] name %q is not a DNS label of at most 53 characters", h.Name)
		}
		if strings.HasPrefix(h.Chart, "oci://") {
			if _, err := ParseChartRef(h.Chart); err != nil {
				return Plan{}, err
			}
			if !versionRE.MatchString(h.Version) {
				return Plan{}, errors.New("plan: [helm] a chart reference needs a version")
			}
		} else {
			if h.Version != "" {
				return Plan{}, errors.New("plan: [helm] version is for chart references; a chart in the repo has its own")
			}
			if t.Chart == "" {
				return Plan{}, errors.New("plan: [helm] needs a chart (a directory in the repo, or oci://<registry>/<chart>)")
			}
			if h.Chart, err = repoPath(p.Root, "[helm] chart", t.Chart); err != nil {
				return Plan{}, err
			}
		}
		for _, v := range t.Values {
			f, err := repoPath(p.Root, "[helm] values", v)
			if err != nil {
				return Plan{}, err
			}
			h.Values = append(h.Values, f)
		}
		if h.Expose, err = resolveExpose("[helm]", t.Expose); err != nil {
			return Plan{}, err
		}
		p.Framework, p.Workload, p.Helm = "helm", WorkloadHelm, &h
	}
	p.PackageManager, p.InstallDir, p.Output, p.Node, p.Sync = "none", p.Root, ".", DefaultNode, map[string]any{}
	if p.Deploy, err = resolveDeploy(cfg.Deploy, p.Workload); err != nil {
		return Plan{}, err
	}
	return p, nil
}
