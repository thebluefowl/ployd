// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/bundle"
	"github.com/thebluefowl/ployd/internal/fakes/k8s"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/operator/workload/manifests"
)

// WP-29: manifests and helm releases project to their own workload members,
// with the bundle and the exposed Service from the resolved config.
func TestReleaseCRBundle(t *testing.T) {
	prj := ProjectRow{ID: "prj_1", TeamID: "team_1", Namespace: "ployd-t-acme", Slug: "web"}
	cfg := map[string]any{"bundleKey": "bundles/x.yaml", "bundleDigest": "sha256:00",
		"manifests": map[string]any{"expose": map[string]any{"service": "web", "port": float64(80)}},
		"helm":      map[string]any{}}
	for typ, get := range map[string]func(v1alpha1.Workload) *v1alpha1.BundleWorkload{
		"manifests": func(w v1alpha1.Workload) *v1alpha1.BundleWorkload { return w.Manifests },
		"helm":      func(w v1alpha1.Workload) *v1alpha1.BundleWorkload { return w.Helm },
	} {
		r, err := releaseCR(prj, EnvironmentRow{ID: "env_1"}, ReleaseRow{ID: "rel_5", Source: "deploy", Workload: typ, ResolvedConfig: cfg})
		if err != nil {
			t.Fatal(err)
		}
		b := get(r.Spec.Workload)
		if b == nil || b.BundleKey != cfg["bundleKey"] || b.Digest != "sha256:00" {
			t.Fatalf("%s release = %+v", typ, r.Spec.Workload)
		}
		if typ == "manifests" && (b.Expose == nil || b.Expose.Service != "web" || b.Expose.Port != 80) {
			t.Fatalf("expose %+v", b.Expose)
		}
		if typ == "helm" && b.Expose != nil {
			t.Fatalf("helm took manifests' expose: %+v", b.Expose)
		}
	}
}

type fakeBundles map[string][]byte

func (f fakeBundles) Get(_ context.Context, key string) ([]byte, error) {
	if b, ok := f[key]; ok {
		return b, nil
	}
	return nil, errors.New("not found")
}

func TestBundleFetch(t *testing.T) {
	data := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n")
	w := &v1alpha1.BundleWorkload{BundleKey: bundle.Key(bundle.Digest(data)), Digest: bundle.Digest(data)}
	r := &EnvironmentReconciler{}
	if _, err := r.bundle(context.Background(), w); err == nil {
		t.Fatal("no object storage")
	}
	store := fakeBundles{w.BundleKey: data}
	r.Workloads.Bundles = store
	if b, err := r.bundle(context.Background(), w); err != nil || string(b) != string(data) {
		t.Fatalf("%q %v", b, err)
	}
	delete(store, w.BundleKey) // cached by digest
	if _, err := r.bundle(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	bad := &v1alpha1.BundleWorkload{BundleKey: "bundles/x.yaml", Digest: "sha256:ff"}
	store["bundles/x.yaml"] = data
	if _, err := r.bundle(context.Background(), bad); err == nil {
		t.Fatal("a bundle that is not what the release recorded")
	}
}

// Objects of the bundle's kinds that carry the bundle label and are not in
// the new render are deleted; everything else stays.
func TestPruneBundle(t *testing.T) {
	const ns = "ployd-t-acme"
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "env-1"}, Spec: v1alpha1.EnvironmentSpec{ID: "env_1"}}
	lbl := func(bundle bool, envID string) map[string]string {
		l := map[string]string{v1alpha1.LabelEnvironment: envID}
		if bundle {
			l[v1alpha1.LabelBundle] = "true"
		}
		return l
	}
	obj := func(o client.Object, name string, l map[string]string) client.Object {
		o.SetNamespace(ns)
		o.SetName(name)
		o.SetLabels(l)
		return o
	}
	c := k8s.NewClient(
		obj(&appsv1.Deployment{}, "keep", lbl(true, "env_1")),
		obj(&appsv1.Deployment{}, "old", lbl(true, "env_1")),
		obj(&corev1.ConfigMap{}, "old-cm", lbl(true, "env_1")),
		obj(&corev1.Service{}, "not-from-a-bundle", lbl(false, "env_1")),
		obj(&corev1.ConfigMap{}, "other-env", lbl(true, "env_2")),
	)
	drivers, _ := workload.NewRegistry(manifests.Driver{})
	r := &EnvironmentReconciler{Client: c, Drivers: drivers}
	keep := obj(&appsv1.Deployment{}, "keep", nil)
	if err := r.pruneBundle(context.Background(), env, []client.Object{keep}); err != nil {
		t.Fatal(err)
	}
	for o, gone := range map[client.Object]bool{
		obj(&appsv1.Deployment{}, "keep", nil): false, obj(&appsv1.Deployment{}, "old", nil): true,
		obj(&corev1.ConfigMap{}, "old-cm", nil): true, obj(&corev1.Service{}, "not-from-a-bundle", nil): false,
		obj(&corev1.ConfigMap{}, "other-env", nil): false,
	} {
		err := c.Get(context.Background(), client.ObjectKeyFromObject(o), o)
		if gone != apierrors.IsNotFound(err) {
			t.Errorf("%T %s: gone=%v, want %v (%v)", o, o.GetName(), apierrors.IsNotFound(err), gone, err)
		}
	}
}
