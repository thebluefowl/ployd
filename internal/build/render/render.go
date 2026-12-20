// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package render turns a manifests or helm project's source into a bundle
// of Kubernetes objects (WP-29), in process: Kustomize through its Go API
// and charts through Helm's template engine, so the build service needs no
// kubectl, kustomize or helm binary. Nothing here talks to a cluster, runs
// a plugin, a Helm hook or a git clone.
package render

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/bundle"
)

// Tree is a source tree: source.Snapshot, which keeps the content of the
// small YAML, template and values files a render reads.
type Tree interface {
	Paths() []string
	Read(p string) ([]byte, error)
}

var kustomizationNames = []string{"kustomization.yaml", "kustomization.yml", "Kustomization"}

// Manifests renders the YAML or Kustomize directory m.Path. Only files
// under root are visible to it.
func Manifests(tree Tree, root string, m plan.Manifests) ([]*unstructured.Unstructured, error) {
	for _, k := range kustomizationNames {
		if _, err := tree.Read(path.Join(m.Path, k)); err == nil {
			return kustomize(tree, root, m.Path)
		}
	}
	var names []string
	for _, p := range tree.Paths() {
		if e := path.Ext(p); (e == ".yaml" || e == ".yml") && under(p, m.Path) {
			names = append(names, p)
		}
	}
	slices.Sort(names)
	var out []*unstructured.Unstructured
	for _, p := range names {
		b, err := tree.Read(p)
		if err != nil {
			return nil, fmt.Errorf("render: %s was not read (a file over 256 KiB, or too many files kept)", p)
		}
		objs, err := bundle.Decode(b)
		if err != nil {
			return nil, fmt.Errorf("render: %s: %w", p, err)
		}
		out = append(out, objs...)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("render: no Kubernetes YAML in %s", m.Path)
	}
	return out, nil
}

func under(p, dir string) bool { return dir == "." || strings.HasPrefix(p, dir+"/") }

func kustomize(tree Tree, root, dir string) ([]*unstructured.Unstructured, error) {
	fsys := filesys.MakeFsInMemory()
	for _, p := range tree.Paths() {
		if !under(p, root) {
			continue
		}
		b, err := tree.Read(p)
		if err != nil {
			continue
		}
		if path.Base(p) == "kustomization.yaml" || path.Base(p) == "kustomization.yml" || path.Base(p) == "Kustomization" {
			if err := noRemote(p, b); err != nil {
				return nil, err
			}
		}
		if err := fsys.MkdirAll("/" + path.Dir(p)); err != nil {
			return nil, err
		}
		if err := fsys.WriteFile("/"+p, b); err != nil {
			return nil, err
		}
	}
	// MakeDefaultOptions: files under the kustomization root only, built-in
	// plugins only (no exec plugins, no Helm inflation).
	res, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(fsys, "/"+dir)
	if err != nil {
		return nil, fmt.Errorf("render: kustomize %s: %w (files over 256 KiB, or outside %s, are not visible)", dir, err, root)
	}
	y, err := res.AsYaml()
	if err != nil {
		return nil, err
	}
	return bundle.Decode(y)
}

// noRemote refuses a kustomization that names a remote base (git clones
// run the git binary with the build service's network).
func noRemote(p string, b []byte) error {
	var k struct {
		Resources  []string `json:"resources"`
		Bases      []string `json:"bases"`
		Components []string `json:"components"`
		HelmCharts []any    `json:"helmCharts"`
	}
	if err := sigsyaml.Unmarshal(b, &k); err != nil {
		return fmt.Errorf("render: %s: %w", p, err)
	}
	if len(k.HelmCharts) > 0 {
		return fmt.Errorf("render: %s: helmCharts is not supported; use a [helm] project", p)
	}
	for _, r := range slices.Concat(k.Resources, k.Bases, k.Components) {
		if strings.Contains(r, "://") || strings.HasPrefix(r, "git@") || strings.Contains(r, ".git/") || strings.HasSuffix(r, ".git") {
			return fmt.Errorf("render: %s: remote base %q is not supported; vendor it into the repository", p, r)
		}
	}
	return nil
}

// Result is a render and what the user should hear about it.
type Result struct {
	Objects  []*unstructured.Unstructured
	Warnings []string
}

// Bundle checks the objects against the guardrails for namespace and
// returns the bundle's stored form and digest.
func Bundle(objs []*unstructured.Unstructured, namespace string, e *plan.Expose) (data []byte, digest string, err error) {
	if err := bundle.Validate(objs, namespace); err != nil {
		return nil, "", err
	}
	if e != nil {
		found := false
		for _, o := range objs {
			if o.GetKind() != "Service" || o.GetName() != e.Service {
				continue
			}
			ports, _, _ := unstructured.NestedSlice(o.Object, "spec", "ports")
			for _, p := range ports {
				if m, _ := p.(map[string]any); m != nil && m["port"] == int64(e.Port) {
					found = true
				}
			}
		}
		if !found {
			return nil, "", fmt.Errorf("render: expose names Service %q port %d, which the bundle does not have", e.Service, e.Port)
		}
	}
	if data, err = bundle.Encode(objs); err != nil {
		return nil, "", err
	}
	return data, bundle.Digest(data), nil
}

// ErrNotAllowed means a chart registry outside the install's allowlist.
var ErrNotAllowed = errors.New("render: chart registry is not allowed")
