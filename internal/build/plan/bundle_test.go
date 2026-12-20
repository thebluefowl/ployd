// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/plan"
)

type mapFiles map[string]string

func (m mapFiles) Has(p string) bool { _, ok := m[p]; return ok }
func (m mapFiles) Read(p string) ([]byte, error) {
	if s, ok := m[p]; ok {
		return []byte(s), nil
	}
	return nil, fs.ErrNotExist
}

// WP-29: [manifests] and [helm] make a render-only plan whose paths are
// repo-relative.
func TestBundlePlans(t *testing.T) {
	p := resolve(t, map[string]string{"apps/web/ployd.toml": "[manifests]\npath = \"k8s\"\n[manifests.expose]\nservice = \"web\"\nport = 80\n"},
		plan.Project{Root: "apps/web"})
	if p.Workload != plan.WorkloadManifests || p.Manifests.Path != "apps/web/k8s" || p.Manifests.Expose.Service != "web" || p.Manifests.Expose.Port != 80 ||
		plan.IsServerImage(p.Workload) {
		t.Fatalf("%+v %+v", p, p.Manifests)
	}
	p = resolve(t, map[string]string{"ployd.toml": "[manifests]\n"}, plan.Project{})
	if p.Manifests.Path != "." || p.Manifests.Expose != nil {
		t.Fatalf("%+v", p.Manifests)
	}
	p = resolve(t, map[string]string{"ployd.toml": "[helm]\nchart = \"charts/web\"\nvalues = [\"v.yaml\"]\nname = \"web\"\n"}, plan.Project{})
	if p.Workload != plan.WorkloadHelm || p.Helm.Chart != "charts/web" || p.Helm.Values[0] != "v.yaml" || p.Helm.Name != "web" {
		t.Fatalf("%+v %+v", p, p.Helm)
	}
	p = resolve(t, map[string]string{"ployd.toml": "[helm]\nchart = \"oci://charts.example.com/acme/web\"\nversion = \"1.2.3\"\n"}, plan.Project{})
	if p.Helm.Chart != "oci://charts.example.com/acme/web" || p.Helm.Version != "1.2.3" {
		t.Fatalf("%+v", p.Helm)
	}
	if _, err := plan.ParseChartRef(p.Helm.Chart); err != nil {
		t.Fatal(err)
	}
}

func TestBundlePlanErrors(t *testing.T) {
	for name, c := range map[string]struct{ toml, want string }{
		"two workloads":       {"[manifests]\n[helm]\nchart = \"c\"\n", "more than one"},
		"with image":          {"[manifests]\n[image]\nref = \"r.io/a:1\"\n", "more than one"},
		"with worker":         {"[helm]\nchart = \"c\"\n[worker]\n", "more than one"},
		"with server":         {"[manifests]\n[server]\nport = 80\n", "need an image"},
		"with jobs":           {"[manifests]\n[[jobs]]\nname = \"j\"\nschedule = \"* * * * *\"\ncommand = \"x\"\n", "need an image"},
		"with pre-deploy":     {"[manifests]\n[deploy]\npre = \"x\"\n", "[deploy] pre"},
		"path escapes":        {"[manifests]\npath = \"../x\"\n", "leaves the repository"},
		"absolute path":       {"[manifests]\npath = \"/etc\"\n", "leaves the repository"},
		"chart escapes":       {"[helm]\nchart = \"../c\"\n", "leaves the repository"},
		"values escape":       {"[helm]\nchart = \"c\"\nvalues = [\"../v.yaml\"]\n", "leaves the repository"},
		"no chart":            {"[helm]\n", "needs a chart"},
		"version for local":   {"[helm]\nchart = \"c\"\nversion = \"1\"\n", "version is for chart references"},
		"oci without version": {"[helm]\nchart = \"oci://r.io/c\"\n", "needs a version"},
		"oci malformed":       {"[helm]\nchart = \"oci://r.io\"\nversion = \"1\"\n", "oci://<registry-host>"},
		"bad name":            {"[helm]\nchart = \"c\"\nname = \"Not_OK\"\n", "DNS label"},
		"bad port":            {"[manifests]\n[manifests.expose]\nservice = \"web\"\nport = 0\n", "expose"},
		"bad service":         {"[manifests]\n[manifests.expose]\nservice = \"A b\"\nport = 80\n", "expose"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := plan.Resolve(mapFiles{"ployd.toml": c.toml}, plan.Project{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestChartRefAllowed(t *testing.T) {
	r, _ := plan.ParseChartRef("oci://charts.example.com:5000/acme/web")
	if r.Host != "charts.example.com:5000" || r.Path != "acme/web" {
		t.Fatalf("%+v", r)
	}
	for list, want := range map[string]bool{"charts.example.com:5000": true, "charts.example.com:5000/acme": true, "charts.example.com:5000/ac": false,
		"charts.example.com": false, "": false} {
		if got := r.Allowed([]string{list}); got != want {
			t.Errorf("allowed by %q = %v", list, got)
		}
	}
}
