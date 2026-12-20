// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package render_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/render"
	"github.com/thebluefowl/ployd/test/fixtures"
)

const ns = "ployd-t-acme"

type tree map[string]string

func (t tree) Paths() []string {
	var out []string
	for p := range t {
		out = append(out, p)
	}
	return out
}

func (t tree) Read(p string) ([]byte, error) {
	if s, ok := t[p]; ok {
		return []byte(s), nil
	}
	return nil, fs.ErrNotExist
}

func fromFS(t *testing.T, fsys fs.FS) tree {
	t.Helper()
	out := tree{}
	if err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		out[p] = string(b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func kinds(objs []*unstructured.Unstructured) string {
	var s []string
	for _, o := range objs {
		s = append(s, o.GetKind()+"/"+o.GetName())
	}
	return strings.Join(s, " ")
}

func resolve(t *testing.T, fsys fs.FS) plan.Plan {
	t.Helper()
	p, err := plan.Resolve(fsPlan{fsys}, plan.Project{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type fsPlan struct{ fs.FS }

func (f fsPlan) Has(p string) bool             { _, err := fs.Stat(f.FS, p); return err == nil }
func (f fsPlan) Read(p string) ([]byte, error) { return fs.ReadFile(f.FS, p) }

func TestManifestsFixtureKustomize(t *testing.T) {
	fsys := fixtures.ManifestsApp()
	p := resolve(t, fsys)
	objs, err := render.Manifests(fromFS(t, fsys), p.Root, *p.Manifests)
	if err != nil {
		t.Fatal(err)
	}
	got := kinds(objs)
	if !strings.Contains(got, "Deployment/web") || !strings.Contains(got, "Service/web") || !strings.Contains(got, "ConfigMap/banner-") {
		t.Fatalf("rendered %s", got)
	}
	data, digest, err := render.Bundle(objs, ns, p.Manifests.Expose)
	if err != nil || !strings.HasPrefix(digest, "sha256:") || len(data) == 0 {
		t.Fatalf("bundle: %v", err)
	}
	// Rendering is deterministic: the digest is the bundle's key.
	objs2, _ := render.Manifests(fromFS(t, fsys), p.Root, *p.Manifests)
	if _, d2, _ := render.Bundle(objs2, ns, p.Manifests.Expose); d2 != digest {
		t.Fatal("two renders differ")
	}
	// A service the bundle lacks, or a port it does not name, is refused.
	for _, e := range []*plan.Expose{{Service: "nope", Port: 80}, {Service: "web", Port: 81}} {
		if _, _, err := render.Bundle(objs, ns, e); err == nil {
			t.Fatalf("exposed %+v", e)
		}
	}
}

func TestManifestsPlainYAML(t *testing.T) {
	tr := tree{
		"k8s/a.yaml":  "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n---\napiVersion: v1\nkind: Service\nmetadata: {name: s}\n",
		"k8s/b.yml":   "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: b}\n",
		"other/c.yml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: c}\n",
	}
	objs, err := render.Manifests(tr, ".", plan.Manifests{Path: "k8s"})
	if err != nil || kinds(objs) != "ConfigMap/a Service/s ConfigMap/b" {
		t.Fatalf("%s %v", kinds(objs), err)
	}
	if _, err := render.Manifests(tr, ".", plan.Manifests{Path: "empty"}); err == nil {
		t.Fatal("no YAML is an error")
	}
}

func TestKustomizeRefusals(t *testing.T) {
	base := "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n"
	for name, c := range map[string]struct {
		kust, want string
	}{
		"remote base":  {"resources:\n  - https://github.com/acme/base//k8s?ref=v1\n", "remote base"},
		"git base":     {"resources:\n  - git@github.com:acme/base.git\n", "remote base"},
		"helm charts":  {"helmCharts:\n  - name: x\n    repo: https://x\n", "helmCharts"},
		"outside root": {"resources:\n  - ../../etc/passwd\n", "kustomize"},
		"missing file": {"resources:\n  - nothing.yaml\n", "kustomize"},
		"exec plugin":  {"resources:\n  - a.yaml\ngenerators:\n  - gen.yaml\n", "kustomize"},
		"valid":        {"resources:\n  - a.yaml\nnamePrefix: p-\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			tr := tree{"k/kustomization.yaml": c.kust, "k/a.yaml": base, "k/gen.yaml": "apiVersion: example.com/v1\nkind: Gen\nmetadata: {name: g}\n"}
			objs, err := render.Manifests(tr, ".", plan.Manifests{Path: "k"})
			if c.want == "" {
				if err != nil || kinds(objs) != "ConfigMap/p-a" {
					t.Fatalf("%s %v", kinds(objs), err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestHelmFixture(t *testing.T) {
	fsys := fixtures.HelmApp()
	p := resolve(t, fsys)
	res, err := render.Helm(context.Background(), fromFS(t, fsys), *p.Helm, render.HelmConfig{Namespace: ns, Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	got := kinds(res.Objects)
	if !strings.Contains(got, "Deployment/hello-web") || !strings.Contains(got, "Service/hello-web") || !strings.Contains(got, "ConfigMap/hello-banner-") {
		t.Fatalf("rendered %s", got)
	}
	if strings.Contains(got, "Job") {
		t.Fatalf("a hook was kept: %s", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "Job/hello-hook") {
		t.Fatalf("warnings %v", res.Warnings)
	}
	if res.Objects[0].GetNamespace() != "" && res.Objects[0].GetNamespace() != ns {
		t.Fatalf("namespace %q", res.Objects[0].GetNamespace())
	}
	if _, _, err := render.Bundle(res.Objects, ns, p.Helm.Expose); err != nil {
		t.Fatal(err)
	}
	// The chart renders in another namespace only if the release says so.
	res, _ = render.Helm(context.Background(), fromFS(t, fsys), *p.Helm, render.HelmConfig{Namespace: "kube-system"})
	if _, _, err := render.Bundle(res.Objects, ns, nil); err == nil || !strings.Contains(err.Error(), "not the team namespace") {
		t.Fatalf("a chart in another namespace: %v", err)
	}
}

func TestHelmValuesAndName(t *testing.T) {
	tr := tree{
		"c/Chart.yaml":             "apiVersion: v2\nname: c\nversion: 0.1.0\n",
		"c/values.yaml":            "a: chart\nb: chart\n",
		"c/templates/cm.yaml":      "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: {{ .Release.Name }}}\ndata: {a: {{ .Values.a }}, b: {{ .Values.b }}}\n",
		"c/templates/_helpers.tpl": "{{- define \"x\" -}}x{{- end -}}",
		"c/templates/NOTES.txt":    "notes {{ .Release.Name }}",
		"v1.yaml":                  "a: one\nb: one\n",
		"v2.yaml":                  "b: two\n",
	}
	res, err := render.Helm(context.Background(), tr, plan.Helm{Chart: "c", Values: []string{"v1.yaml", "v2.yaml"}},
		render.HelmConfig{Namespace: ns, Name: "slug"})
	if err != nil || len(res.Objects) != 1 {
		t.Fatalf("%v %v", res, err)
	}
	d, _, _ := unstructured.NestedStringMap(res.Objects[0].Object, "data")
	if res.Objects[0].GetName() != "slug" || d["a"] != "one" || d["b"] != "two" {
		t.Fatalf("%v", res.Objects[0].Object)
	}
	res, _ = render.Helm(context.Background(), tr, plan.Helm{Chart: "c", Name: "mine"}, render.HelmConfig{Namespace: ns, Name: "slug"})
	if res.Objects[0].GetName() != "mine" {
		t.Fatal("the plan's name wins")
	}
	if _, err := render.Helm(context.Background(), tr, plan.Helm{Chart: "c", Values: []string{"missing.yaml"}}, render.HelmConfig{}); err == nil {
		t.Fatal("missing values file")
	}
	if _, err := render.Helm(context.Background(), tree{}, plan.Helm{Chart: "c"}, render.HelmConfig{}); err == nil {
		t.Fatal("no chart")
	}
}

func TestHelmOCI(t *testing.T) {
	var pulled string
	cfg := render.HelmConfig{Namespace: ns, ChartRegistries: []string{"charts.example.com/acme"},
		Pull: func(_ context.Context, ref plan.ChartRef, version string) (*chart.Chart, error) {
			pulled = ref.Host + "/" + ref.Path + ":" + version
			return &chart.Chart{Metadata: &chart.Metadata{APIVersion: "v2", Name: "c", Version: "1.2.3"},
				Templates: []*chart.File{{Name: "templates/cm.yaml", Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}\n")}}}, nil
		}}
	res, err := render.Helm(context.Background(), tree{}, plan.Helm{Chart: "oci://charts.example.com/acme/web", Version: "1.2.3"}, cfg)
	if err != nil || len(res.Objects) != 1 || pulled != "charts.example.com/acme/web:1.2.3" {
		t.Fatalf("%v %q %v", res, pulled, err)
	}
	pulled = ""
	for _, ref := range []string{"oci://charts.example.com/other/web", "oci://evil.example.com/acme/web"} {
		_, err = render.Helm(context.Background(), tree{}, plan.Helm{Chart: ref, Version: "1"}, cfg)
		if !errors.Is(err, render.ErrNotAllowed) || pulled != "" {
			t.Fatalf("%s: %v pulled %q", ref, err, pulled)
		}
	}
	cfg.ChartRegistries = nil
	if _, err = render.Helm(context.Background(), tree{}, plan.Helm{Chart: "oci://charts.example.com/acme/web", Version: "1"}, cfg); !errors.Is(err, render.ErrNotAllowed) {
		t.Fatalf("an empty allowlist admits nothing: %v", err)
	}
}
