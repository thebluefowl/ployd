// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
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
	if !slices.Equal(names, []string{"http", "https", "http-preview", "https-preview", ListenerDomainsHTTP}) {
		t.Fatalf("listeners = %v", names)
	}
	// The redirect route (control-plane namespace) must be admitted by the
	// hostname-less HTTP listener.
	sel := ls[len(ls)-1].(map[string]any)["allowedRoutes"].(map[string]any)["namespaces"].(map[string]any)["selector"].(map[string]any)
	if sel["matchExpressions"].([]any)[0].(map[string]any)["key"] != v1alpha1.LabelHTTPRoutes {
		t.Fatalf("http-domains selector = %v", sel)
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
	srv, err := releaseCR(prj, env, ReleaseRow{ID: "rel_2", Source: "rollback", Workload: "node-server", ImageRef: &digest})
	if err != nil {
		t.Fatal(err)
	}
	if srv.Spec.Workload.NodeServer.Image != digest || srv.Spec.Workload.SPA != nil || srv.Spec.ResolvedConfig != nil ||
		srv.Spec.Workload.NodeServer.Port != 3000 || *srv.Spec.Workload.NodeServer.TerminationGracePeriodSeconds != GraceDefault {
		t.Fatalf("server release = %+v", srv.Spec)
	}
}

func TestNodeServerSpec(t *testing.T) {
	img, port, health, next := "r@sha256:00", int32(8080), "/healthz", "nextjs"
	got := nodeServerSpec(ProjectRow{Framework: &next}, ReleaseRow{ImageRef: &img, Port: &port, HealthPath: &health})
	if got.Image != img || got.Port != 8080 || got.HealthPath != "/healthz" || *got.TerminationGracePeriodSeconds != GraceNextJS {
		t.Fatalf("%+v", got)
	}
	got = nodeServerSpec(ProjectRow{}, ReleaseRow{ImageRef: &img, ResolvedConfig: map[string]any{
		"build":  map[string]any{"framework": "nextjs"},
		"server": map[string]any{"port": float64(4000), "health_path": "/up", "shutdown_grace": "2m", "route_timeout": "5m", "start": "node s.js"},
	}})
	if got.Port != 4000 || got.HealthPath != "/up" || *got.TerminationGracePeriodSeconds != 120 || got.RouteTimeoutSeconds != 300 ||
		len(got.Command) != 3 || got.Command[2] != "node s.js" {
		t.Fatalf("%+v", got)
	}
	got = nodeServerSpec(ProjectRow{}, ReleaseRow{ImageRef: &img, ResolvedConfig: map[string]any{"build": map[string]any{"framework": "nextjs"}}})
	if *got.TerminationGracePeriodSeconds != GraceNextJS {
		t.Fatal("Next.js from ployd.toml gets 90 s")
	}
}

func TestRuntimeEnv(t *testing.T) {
	vars := []db.EnvVar{
		{Key: "A", Kind: "runtime", Scope: "production", Value: "prod"},
		{Key: "A", Kind: "runtime", Scope: "preview", Value: "prev"},
		{Key: "A", Kind: "runtime", Scope: "branch:feat", Value: "feat"},
		{Key: "PUBLIC_X", Kind: "runtime_public", Scope: "production", Value: "x"},
		{Key: "NPM_TOKEN", Kind: "build", Scope: "production", Value: "secret"},
	}
	if got := RuntimeEnv(vars, EnvironmentRow{Kind: "production"}); len(got) != 2 || got["A"] != "prod" || got["PUBLIC_X"] != "x" {
		t.Fatal("production", got)
	}
	feat, other := "feat", "other"
	if got := RuntimeEnv(vars, EnvironmentRow{Kind: "preview", RefBranch: &feat}); got["A"] != "feat" || len(got) != 1 {
		t.Fatal("branch override", got)
	}
	if got := RuntimeEnv(vars, EnvironmentRow{Kind: "preview", RefBranch: &other}); got["A"] != "prev" {
		t.Fatal("preview", got)
	}
	// A fork's preview gets no project values at all (WP-12).
	if got := RuntimeEnv(vars, EnvironmentRow{Kind: "preview", RefBranch: &feat, FromFork: true}); len(got) != 0 {
		t.Fatal("fork preview", got)
	}
}

func TestOutboxBackoff(t *testing.T) {
	if outboxBackoff(1) != 10*time.Second || outboxBackoff(3) != 40*time.Second || outboxBackoff(50) != 5*time.Minute {
		t.Fatal(outboxBackoff(1), outboxBackoff(3), outboxBackoff(50))
	}
}

func TestSameKeys(t *testing.T) {
	data := map[string][]byte{"A": nil, "B": nil}
	if !sameKeys(data, map[string]string{"A": "1", "B": "2"}) {
		t.Fatal("same keys differ")
	}
	if sameKeys(data, map[string]string{"A": "1", "B": "2", "CRON_SECRET": "x"}) || sameKeys(data, map[string]string{"A": "1"}) ||
		sameKeys(data, map[string]string{"A": "1", "C": "2"}) {
		t.Fatal("different keys match")
	}
}

func TestExternalEnv(t *testing.T) {
	ext := func(key, scope, store string) db.EnvVar {
		return db.EnvVar{Key: key, Kind: "runtime", Scope: scope, Source: db.SourceExternal, ExtStore: &store, ExtKey: new("kv/" + key)}
	}
	vars := []db.EnvVar{
		ext("PW", "production", "vault"),
		{Key: "PLAIN", Kind: "runtime", Scope: "production", Value: "x"},
		ext("PLAIN2", "preview", "vault"),
		{Key: "PLAIN2", Kind: "runtime", Scope: "branch:feat", Value: "y"},
		ext("BUILD", "production", "vault"),
	}
	vars[4].Kind = "build"
	prod := EnvironmentRow{Kind: "production"}
	if got := ExternalEnv(vars, prod); len(got) != 1 || got["PW"].ExtKey == nil {
		t.Fatal("production externals", got)
	}
	if got := RuntimeEnv(vars, prod); len(got) != 1 || got["PLAIN"] != "x" {
		t.Fatal("an external value is never in the plain env", got)
	}
	feat := "feat"
	prev := EnvironmentRow{Kind: "preview", RefBranch: new("other")}
	if got := ExternalEnv(vars, prev); len(got) != 1 || got["PLAIN2"].ExtKey == nil {
		t.Fatal("preview", got)
	}
	// A later scope replaces a variable of the other source.
	b := EnvironmentRow{Kind: "preview", RefBranch: &feat}
	if got := ExternalEnv(vars, b); len(got) != 0 || RuntimeEnv(vars, b)["PLAIN2"] != "y" {
		t.Fatal("branch override", got)
	}
}

func TestRenderExternalSecret(t *testing.T) {
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Namespace: "ployd-t-acme", Name: "env-1"}}
	prop := "password"
	refs := map[string]db.EnvVar{
		"B": {Key: "B", ExtStore: new("vault"), ExtKey: new("kv/b"), ExtProperty: &prop},
		"A": {Key: "A", ExtStore: new("vault"), ExtKey: new("kv/a")},
	}
	u := renderExternalSecret(env, "env-1-ext", labels("team_x", "prj_x", "env_x", ""), refs, map[string]string{"vault": "ClusterSecretStore"})
	spec := u.Object["spec"].(map[string]any)
	data := spec["data"].([]any)
	a, b := data[0].(map[string]any), data[1].(map[string]any)
	if u.GroupVersionKind() != ExternalSecretGVK || u.GetNamespace() != "ployd-t-acme" || u.GetLabels()[v1alpha1.LabelTeam] != "team_x" ||
		spec["secretStoreRef"].(map[string]any)["kind"] != "ClusterSecretStore" || spec["secretStoreRef"].(map[string]any)["name"] != "vault" ||
		spec["target"].(map[string]any)["name"] != "env-1-ext" || spec["target"].(map[string]any)["creationPolicy"] != "Owner" ||
		a["secretKey"] != "A" || a["remoteRef"].(map[string]any)["property"] != nil ||
		b["secretKey"] != "B" || b["remoteRef"].(map[string]any)["property"] != "password" || b["remoteRef"].(map[string]any)["key"] != "kv/b" {
		t.Fatalf("%v", u.Object)
	}
}

// WP-29: worker and image releases project to their own workload members.
func TestReleaseCRWorkerAndImage(t *testing.T) {
	digest, port, health := "r@sha256:00", int32(8080), "/"
	prj := ProjectRow{ID: "prj_1", TeamID: "team_1", Namespace: "ployd-t-acme", Slug: "web"}
	env := EnvironmentRow{ID: "env_1"}
	w, err := releaseCR(prj, env, ReleaseRow{ID: "rel_3", Source: "deploy", Workload: "worker", ImageRef: &digest,
		ResolvedConfig: map[string]any{"worker": map[string]any{"replicas": float64(3)},
			"server": map[string]any{"start": "node q.js", "shutdownGraceSeconds": float64(20)}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Spec.Workload; got.Worker == nil || got.NodeServer != nil || got.Image != nil || got.Worker.Image != digest ||
		got.Worker.Replicas != 3 || got.Worker.Command[2] != "node q.js" || *got.Worker.TerminationGracePeriodSeconds != 20 {
		t.Fatalf("worker release = %+v", got)
	}
	i, err := releaseCR(prj, env, ReleaseRow{ID: "rel_4", Source: "rollback", Workload: "image", ImageRef: &digest,
		Port: &port, HealthPath: &health})
	if err != nil {
		t.Fatal(err)
	}
	if got := i.Spec.Workload; got.Image == nil || got.NodeServer != nil || got.Worker != nil || got.Image.Image != digest ||
		got.Image.Port != 8080 || got.Image.HealthPath != "/" {
		t.Fatalf("image release = %+v", got)
	}
}

// WP-29: stateful releases carry their volume, and any release carries its
// pinned sidecars.
func TestReleaseCRStatefulAndSidecars(t *testing.T) {
	digest := "r@sha256:00"
	prj := ProjectRow{ID: "prj_1", TeamID: "team_1", Namespace: "ployd-t-acme", Slug: "web"}
	cfg := map[string]any{
		"stateful": map[string]any{"size": "5Gi", "mountPath": "/data", "replicas": float64(2)},
		"sidecars": []any{map[string]any{"name": "proxy", "image": "x/y:1", "pinned": "x/y@sha256:11", "ports": []any{float64(9000)},
			"env": map[string]any{"B": "2", "A": "1"}, "command": []any{"run"}, "startBefore": true, "cpu": "100m", "memory": "128Mi"}}}
	r, err := releaseCR(prj, EnvironmentRow{ID: "env_1"}, ReleaseRow{ID: "rel_5", Source: "deploy", Workload: "stateful",
		ImageRef: &digest, ResolvedConfig: cfg})
	if err != nil {
		t.Fatal(err)
	}
	w := r.Spec.Workload
	if w.Stateful == nil || w.NodeServer != nil || w.Stateful.Image != digest || w.Stateful.Size != "5Gi" ||
		w.Stateful.MountPath != "/data" || w.Stateful.Replicas != 2 {
		t.Fatalf("stateful release = %+v", w.Stateful)
	}
	if len(w.Sidecars) != 1 {
		t.Fatalf("sidecars %+v", w.Sidecars)
	}
	if s := w.Sidecars[0]; s.Name != "proxy" || s.Image != "x/y@sha256:11" || s.Ports[0] != 9000 || !s.StartBefore || s.Command[0] != "run" ||
		s.CPU != "100m" || s.Memory != "128Mi" || s.Env[0].Name != "A" || s.Env[1].Value != "2" {
		t.Fatalf("sidecar %+v", s)
	}
	n, _ := releaseCR(prj, EnvironmentRow{ID: "env_1"}, ReleaseRow{ID: "rel_6", Source: "deploy", Workload: "node-server", ImageRef: &digest, ResolvedConfig: cfg})
	if len(n.Spec.Workload.Sidecars) != 1 || n.Spec.Workload.Stateful != nil {
		t.Fatalf("node-server release = %+v", n.Spec.Workload)
	}
}
