// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package main

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/thebluefowl/ployd/internal/preflight"
)

// The check names are the values preflight.skip takes (documented in
// values.yaml and asserted by the e2e suite).
func TestCheckNames(t *testing.T) {
	cs := fake.NewClientset()
	dc := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	var names []string
	for _, c := range checks(context.Background(), options{gatewayEnabled: true}, cs, dc) {
		names = append(names, c.Name())
	}
	want := []string{"kubernetes-version", "networkpolicy", "storage-class", "builder-pool",
		"gateway-api", "dns01", "object-store", "postgres", "backup-plugin"}
	if !slices.Equal(names, want) {
		t.Fatalf("checks %v, want %v", names, want)
	}
	// gateway.enabled off: the Gateway API check is skipped, not removed.
	for _, c := range checks(context.Background(), options{}, cs, dc) {
		if c.Name() == "gateway-api" {
			if r := c.Run(context.Background()); r.Status != preflight.Skip {
				t.Errorf("gateway off: %v", r)
			}
		}
	}
}

func TestCloudflareTokenFromSecret(t *testing.T) {
	cs := fake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cf", Namespace: "cert-manager"},
		Data:       map[string][]byte{"api-token": []byte("tok")},
	})
	if v, err := secretKey(context.Background(), cs, "cert-manager/cf", "api-token"); err != nil || v != "tok" {
		t.Fatalf("%q %v", v, err)
	}
	for _, ref := range []string{"cf", "cert-manager/missing"} {
		if _, err := secretKey(context.Background(), cs, ref, "api-token"); err == nil {
			t.Errorf("%s: no error", ref)
		}
	}
	if _, err := secretKey(context.Background(), cs, "cert-manager/cf", "other"); err == nil {
		t.Error("missing key: no error")
	}
}

func TestSplitList(t *testing.T) {
	if got := splitList(" a, ,b,"); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatal(got)
	}
}
