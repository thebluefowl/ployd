// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package crds

import (
	"strings"
	"testing"

	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	ploydchart "github.com/thebluefowl/ployd/charts/ployd"
)

func versions(names ...string) *apiextv1.CustomResourceDefinition {
	c := &apiextv1.CustomResourceDefinition{}
	for _, n := range names {
		c.Spec.Versions = append(c.Spec.Versions, apiextv1.CustomResourceDefinitionVersion{Name: n})
	}
	return c
}

func TestCheckForward(t *testing.T) {
	if err := CheckForward("x", []string{"v1alpha1"}, versions("v1alpha1", "v1beta1")); err != nil {
		t.Fatal(err)
	}
	if err := CheckForward("x", nil, versions("v1alpha1")); err != nil {
		t.Fatal(err)
	}
	err := CheckForward("x", []string{"v1alpha1", "v1beta1"}, versions("v1alpha1"))
	if err == nil || !strings.Contains(err.Error(), "downgrades are not supported") {
		t.Fatalf("got %v, want a downgrade refusal", err)
	}
}

func TestSetConversion(t *testing.T) {
	one := versions("v1alpha1")
	if err := setConversion(one, nil); err != nil || one.Spec.Conversion != nil {
		t.Fatalf("single version: %v %v", err, one.Spec.Conversion)
	}
	two := versions("v1alpha1", "v1beta1")
	if err := setConversion(two, nil); err == nil {
		t.Fatal("two versions without a webhook must fail")
	}
	if err := setConversion(two, &Webhook{Namespace: "n", Service: "s", Port: 9443}); err != nil ||
		two.Spec.Conversion.Strategy != apiextv1.WebhookConverter {
		t.Fatalf("two versions: %v %v", err, two.Spec.Conversion)
	}
}

// The embedded CRDs parse strictly and each has exactly one version until
// a conversion webhook ships.
func TestEmbeddedCRDs(t *testing.T) {
	files, err := ploydchart.CRDs.ReadDir("crds")
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs: %v", err)
	}
	for _, f := range files {
		raw, _ := ploydchart.CRDs.ReadFile("crds/" + f.Name())
		var c apiextv1.CustomResourceDefinition
		if err := yaml.UnmarshalStrict(raw, &c); err != nil {
			t.Fatalf("%s: %v", f.Name(), err)
		}
		if len(c.Spec.Versions) != 1 {
			t.Errorf("%s: %d versions; add the conversion webhook (docs/UPGRADING.md) first", f.Name(), len(c.Spec.Versions))
		}
	}
}
