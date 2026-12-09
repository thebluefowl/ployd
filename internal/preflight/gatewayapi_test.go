// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func crd(name, bundle string, versions ...string) *unstructured.Unstructured {
	var vs []any
	for _, v := range versions {
		vs = append(vs, map[string]any{"name": v, "served": true, "storage": v == versions[0]})
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"versions": vs},
	}}
	if bundle != "" {
		u.SetAnnotations(map[string]string{bundleVersionAnnotation: bundle})
	}
	return u
}

func gatewayClass(name string, accepted bool) *unstructured.Unstructured {
	status := "False"
	if accepted {
		status = "True"
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "GatewayClass",
		"metadata":   map[string]any{"name": name},
		"status":     map[string]any{"conditions": []any{map[string]any{"type": "Accepted", "status": status}}},
	}}
}

func standardCRDs(bundle string) []runtime.Object {
	return []runtime.Object{
		crd("gatewayclasses.gateway.networking.k8s.io", bundle, "v1", "v1beta1"),
		crd("gateways.gateway.networking.k8s.io", bundle, "v1", "v1beta1"),
		crd("httproutes.gateway.networking.k8s.io", bundle, "v1", "v1beta1"),
		crd("referencegrants.gateway.networking.k8s.io", bundle, "v1beta1"),
	}
}

func runGateway(t *testing.T, objs ...runtime.Object) Result {
	t.Helper()
	scheme := runtime.NewScheme()
	dc := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		crdGVR:          "CustomResourceDefinitionList",
		gatewayClassGVR: "GatewayClassList",
	}, objs...)
	return (&GatewayAPI{Client: dc, MinVersion: "v1.2.0", ClassName: "ployd"}).Run(context.Background())
}

func TestGatewayAPI(t *testing.T) {
	full := append(standardCRDs("v1.4.1"),
		crd("xlistenersets.gateway.networking.x-k8s.io", "v1.4.1", "v1alpha1"),
		gatewayClass("ployd", true))
	if res := runGateway(t, full...); res.Status != Pass || !strings.Contains(res.Message, "v1.4.1") {
		t.Fatalf("complete install: %s %q %v", res.Status, res.Message, res.Details)
	}

	res := runGateway(t)
	if res.Status != Fail || !strings.Contains(res.Message, "not installed") || len(res.Details) != 4 {
		t.Fatalf("no CRDs: %s %q %v", res.Status, res.Message, res.Details)
	}

	res = runGateway(t, append(standardCRDs("v1.0.0"), gatewayClass("ployd", true))...)
	if res.Status != Fail || !strings.Contains(strings.Join(res.Details, "\n"), "older than v1.2.0") {
		t.Fatalf("old bundle: %s %q %v", res.Status, res.Message, res.Details)
	}

	old := standardCRDs("v1.3.0")
	old[2] = crd("httproutes.gateway.networking.k8s.io", "v1.3.0", "v1beta1")
	res = runGateway(t, old...)
	if res.Status != Fail || !strings.Contains(strings.Join(res.Details, "\n"), "does not serve v1") {
		t.Fatalf("v1 not served: %s %v", res.Status, res.Details)
	}

	noAnn := standardCRDs("v1.3.0")
	noAnn[0] = crd("gatewayclasses.gateway.networking.k8s.io", "", "v1")
	if res := runGateway(t, noAnn...); res.Status != Fail {
		t.Fatalf("missing annotation: %v", res)
	}

	// No ListenerSet and no GatewayClass: installs, with warnings.
	res = runGateway(t, standardCRDs("v1.3.0")...)
	if res.Status != Warn || len(res.Details) != 2 {
		t.Fatalf("warnings: %s %v", res.Status, res.Details)
	}
	res = runGateway(t, append(standardCRDs("v1.3.0"), crd("listenersets.gateway.networking.k8s.io", "v1.5.0", "v1"), gatewayClass("ployd", false))...)
	if res.Status != Warn || !strings.Contains(res.Details[0], "not Accepted") {
		t.Fatalf("class not accepted: %s %v", res.Status, res.Details)
	}
}
