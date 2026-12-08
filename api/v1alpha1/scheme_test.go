// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1_test

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

func TestAllKindsRegistered(t *testing.T) {
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Project", "Environment", "Release", "Domain", "Job", "PloydConfig"} {
		for _, k := range []string{kind, kind + "List"} {
			if !s.Recognizes(v1alpha1.GroupVersion.WithKind(k)) {
				t.Errorf("%s not registered", k)
			}
		}
	}
}

func TestReleaseDeepCopyIsIndependent(t *testing.T) {
	r := &v1alpha1.Release{Spec: v1alpha1.ReleaseSpec{
		Workload: v1alpha1.Workload{Type: v1alpha1.WorkloadSPA, SPA: &v1alpha1.SPAWorkload{ManifestKey: "manifests/a.json"}},
	}}
	c := r.DeepCopy()
	c.Spec.Workload.SPA.ManifestKey = "manifests/b.json"
	if r.Spec.Workload.SPA.ManifestKey != "manifests/a.json" {
		t.Fatal("deep copy shares the SPA workload")
	}
}
