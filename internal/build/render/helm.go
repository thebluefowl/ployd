// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package render

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/releaseutil"

	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/bundle"
)

// HelmConfig is what a chart render needs besides the plan.
type HelmConfig struct {
	// Namespace is the team namespace (.Release.Namespace).
	Namespace string
	// Name is the release name when the plan names none.
	Name string
	// ChartRegistries is the platform admin's allowlist for oci:// charts.
	ChartRegistries []string
	// Pull fetches an oci:// chart (default PullOCI).
	Pull func(ctx context.Context, ref plan.ChartRef, version string) (*chart.Chart, error)
}

// PullOCI pulls a chart from an OCI registry, anonymously.
// shortcut: no ctx cancellation (the Helm registry client takes none) and
// no credentials, so private registries are out; upgrade when asked.
func PullOCI(_ context.Context, ref plan.ChartRef, version string) (*chart.Chart, error) {
	c, err := registry.NewClient()
	if err != nil {
		return nil, err
	}
	res, err := c.Pull(ref.Host+"/"+ref.Path+":"+version, registry.PullOptWithChart(true))
	if err != nil {
		return nil, fmt.Errorf("render: pulling chart %s/%s:%s: %w", ref.Host, ref.Path, version, err)
	}
	return loader.LoadArchive(bytes.NewReader(res.Chart.Data))
}

// Helm renders a chart with its values into objects. Hooks are dropped with
// a warning; CRDs of the chart's crds/ directory are ignored with one.
func Helm(ctx context.Context, tree Tree, h plan.Helm, cfg HelmConfig) (Result, error) {
	var res Result
	var ch *chart.Chart
	var err error
	if strings.HasPrefix(h.Chart, "oci://") {
		ref, err := plan.ParseChartRef(h.Chart)
		if err != nil {
			return res, err
		}
		if !ref.Allowed(cfg.ChartRegistries) {
			return res, fmt.Errorf("%w: %s (ask a platform admin to add it to ployd.chartRegistries)", ErrNotAllowed, ref.Host)
		}
		pull := cfg.Pull
		if pull == nil {
			pull = PullOCI
		}
		if ch, err = pull(ctx, ref, h.Version); err != nil {
			return res, err
		}
	} else {
		var files []*loader.BufferedFile
		for _, p := range tree.Paths() {
			if !under(p, h.Chart) {
				continue
			}
			b, err := tree.Read(p)
			if err != nil {
				continue // not a text file the render can use
			}
			rel := strings.TrimPrefix(strings.TrimPrefix(p, h.Chart), "/")
			files = append(files, &loader.BufferedFile{Name: rel, Data: b})
		}
		if ch, err = loader.LoadFiles(files); err != nil {
			return res, fmt.Errorf("render: chart %s: %w", h.Chart, err)
		}
	}
	if err := ch.Validate(); err != nil {
		return res, fmt.Errorf("render: chart: %w", err)
	}
	if ch.Metadata.Type == "library" {
		return res, fmt.Errorf("render: chart %s is a library chart", ch.Name())
	}
	vals := map[string]any{}
	for _, f := range h.Values {
		b, err := tree.Read(f)
		if err != nil {
			return res, fmt.Errorf("render: values file %s was not read (missing, or over 256 KiB)", f)
		}
		v, err := chartutil.ReadValues(b)
		if err != nil {
			return res, fmt.Errorf("render: %s: %w", f, err)
		}
		vals = chartutil.CoalesceTables(v, vals) // later files win
	}
	name := h.Name
	if name == "" {
		name = cfg.Name
	}
	if err := chartutil.ProcessDependencies(ch, vals); err != nil {
		return res, fmt.Errorf("render: chart dependencies: %w", err)
	}
	caps := chartutil.DefaultCapabilities.Copy()
	rv, err := chartutil.ToRenderValues(ch, vals, chartutil.ReleaseOptions{Name: name, Namespace: cfg.Namespace,
		Revision: 1, IsInstall: true}, caps)
	if err != nil {
		return res, fmt.Errorf("render: chart values: %w", err)
	}
	out, err := engine.Render(ch, rv)
	if err != nil {
		return res, fmt.Errorf("render: chart templates: %w", err)
	}
	for k := range out {
		if strings.HasSuffix(k, "NOTES.txt") {
			delete(out, k)
		}
	}
	hooks, manifests, err := releaseutil.SortManifests(out, caps.APIVersions, releaseutil.InstallOrder)
	if err != nil {
		return res, fmt.Errorf("render: chart manifests: %w", err)
	}
	if len(hooks) > 0 {
		var hn []string
		for _, hk := range hooks {
			hn = append(hn, hk.Kind+"/"+hk.Name)
		}
		slices.Sort(hn)
		res.Warnings = append(res.Warnings, "Helm hooks are not run; skipped "+strings.Join(hn, ", "))
	}
	if n := len(ch.CRDObjects()); n > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("the chart's %d CRD file(s) are not installed (CRDs are cluster-scoped)", n))
	}
	for _, m := range manifests {
		objs, err := bundle.Decode([]byte(m.Content))
		if err != nil {
			return res, fmt.Errorf("render: %s: %w", path.Base(m.Name), err)
		}
		res.Objects = append(res.Objects, objs...)
	}
	return res, nil
}
