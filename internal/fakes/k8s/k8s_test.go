// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package k8s_test

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/fakes/k8s"
)

func TestFakeClientRoundTripsPloydKinds(t *testing.T) {
	ctx := context.Background()
	env := &v1alpha1.Environment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ployd-t-acme", Name: "web-production"},
		Spec: v1alpha1.EnvironmentSpec{
			ID: "env_1", ProjectRef: v1alpha1.ObjectRef{Name: "web"},
			Kind: v1alpha1.EnvironmentProduction, Hostnames: []string{"web.example.com"},
		},
	}
	c := k8s.NewClient(env)

	var got v1alpha1.Environment
	if err := c.Get(ctx, client.ObjectKeyFromObject(env), &got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Hostnames[0] != "web.example.com" {
		t.Fatalf("hostnames = %v", got.Spec.Hostnames)
	}

	// Status is a subresource: a plain Update does not change it.
	got.Status.Phase = v1alpha1.PhaseRunning
	if err := c.Update(ctx, &got); err != nil {
		t.Fatal(err)
	}
	var after v1alpha1.Environment
	if err := c.Get(ctx, client.ObjectKeyFromObject(env), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.Phase != "" {
		t.Fatalf("Update wrote status: %q", after.Status.Phase)
	}
	after.Status.Phase = v1alpha1.PhaseRunning
	if err := c.Status().Update(ctx, &after); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(env), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("Status().Update did not write status: %q", got.Status.Phase)
	}

	var cfgs v1alpha1.PloydConfigList
	if err := c.List(ctx, &cfgs); err != nil {
		t.Fatal(err)
	}
}
