// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"slices"
	"testing"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

func TestNames(t *testing.T) {
	id := "rel_01jf3vc12b4c6d8e0f2g4h6j8k"
	if CRName(id) != "rel-01jf3vc12b4c6d8e0f2g4h6j8k" || IDFromCRName(CRName(id)) != id {
		t.Fatalf("CRName/IDFromCRName round trip: %q", CRName(id))
	}
	if ManifestKey(id) != "manifests/"+id+".json" {
		t.Fatal(ManifestKey(id))
	}
}

func TestRouteHostnames(t *testing.T) {
	doms := []string{"apps.acme.com", "preview.acme.com"}
	got := routeHostnames([]string{"web.apps.acme.com", "a.b.apps.acme.com", "shop.com", "web-pr-3.preview.acme.com",
		"apps.acme.com"}, doms)
	if !slices.Equal(got, []string{"web.apps.acme.com", "web-pr-3.preview.acme.com"}) {
		t.Fatalf("routeHostnames = %v", got)
	}
	if s := sectionsFor(got, doms); !slices.Equal(s, []int{0, 1}) {
		t.Fatalf("sectionsFor = %v", s)
	}
}

func TestDomains(t *testing.T) {
	cfg := &v1alpha1.PloydConfig{Spec: v1alpha1.PloydConfigSpec{MainDomain: "apps.acme.com", PreviewDomain: "apps.acme.com"}}
	if d := domains(cfg); !slices.Equal(d, []string{"apps.acme.com"}) {
		t.Fatalf("same preview domain: %v", d)
	}
	cfg.Spec.PreviewDomain = "pre.acme.com"
	if d := domains(cfg); !slices.Equal(d, []string{"apps.acme.com", "pre.acme.com"}) {
		t.Fatalf("domains = %v", d)
	}
	gw := gatewayObject(GatewayConfig{Namespace: "ployd-system", ClassName: "ployd"}, domains(cfg))
	ls := gw.Object["spec"].(map[string]any)["listeners"].([]any)
	var names []string
	for _, l := range ls {
		names = append(names, l.(map[string]any)["name"].(string))
	}
	if !slices.Equal(names, []string{"http", "https", "http-preview", "https-preview"}) {
		t.Fatalf("listeners = %v", names)
	}
}

func TestReleaseCR(t *testing.T) {
	bld, sha, digest := "bld_1", "0123456789abcdef0123456789abcdef01234567", "r@sha256:00"
	prj := ProjectRow{ID: "prj_1", TeamID: "team_1", Namespace: "ployd-t-acme", Slug: "web"}
	env := EnvironmentRow{ID: "env_1"}
	spa, err := releaseCR(prj, env, ReleaseRow{ID: "rel_1", Source: "deploy", Workload: "spa", BuildID: &bld,
		CommitSHA: &sha, Pinned: true, ResolvedConfig: map[string]any{"a": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if spa.Name != "rel-1" || spa.Spec.Workload.SPA.ManifestKey != "manifests/rel_1.json" || spa.Spec.EnvironmentRef.Name != "env-1" ||
		spa.Labels[v1alpha1.LabelPinned] != "true" || spa.Labels[v1alpha1.LabelEnvironment] != "env_1" ||
		string(spa.Spec.ResolvedConfig.Raw) != `{"a":1}` {
		t.Fatalf("spa release = %+v %v", spa.Spec, spa.Labels)
	}
	srv, err := releaseCR(prj, env, ReleaseRow{ID: "rel_2", Source: "rollback", Workload: "node-server", ImageDigest: &digest})
	if err != nil {
		t.Fatal(err)
	}
	if srv.Spec.Workload.NodeServer.Image != digest || srv.Spec.Workload.SPA != nil || srv.Spec.ResolvedConfig != nil {
		t.Fatalf("server release = %+v", srv.Spec)
	}
}
