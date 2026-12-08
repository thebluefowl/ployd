// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package k8s gives tests in other packages a typed, in-memory Kubernetes
// client that knows Ployd's CRDs (api/v1alpha1) and the built-in kinds.
//
// Ployd's controllers and the API use controller-runtime's client, so this
// is a controller-runtime fake client rather than a client-gen clientset:
//
//	c := k8s.NewClient(&v1alpha1.Project{...})
//	var p v1alpha1.Project
//	err := c.Get(ctx, client.ObjectKey{Namespace: "ployd-t-acme", Name: "web"}, &p)
//
// Every Ployd kind has its status subresource, as on a real cluster: Update
// leaves status alone and Status().Update leaves spec alone. The fake does
// not run the CRDs' CEL or OpenAPI validation; the envtest suite in
// api/v1alpha1 covers that against a real API server.
package k8s

import (
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// Scheme returns a new scheme with the client-go kinds and Ployd's kinds.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(v1alpha1.AddToScheme(s))
	return s
}

// statusObjects are the Ployd kinds that have a status subresource.
func statusObjects() []client.Object {
	return []client.Object{
		&v1alpha1.Project{}, &v1alpha1.Environment{}, &v1alpha1.Release{},
		&v1alpha1.Domain{}, &v1alpha1.Job{}, &v1alpha1.PloydConfig{},
	}
}

// NewClientBuilder returns a fake client builder with the Ployd scheme and
// status subresources, for tests that need interceptors or indexes.
func NewClientBuilder() *fake.ClientBuilder {
	return fake.NewClientBuilder().
		WithScheme(Scheme()).
		WithStatusSubresource(statusObjects()...)
}

// NewClient returns a fake client holding objs.
func NewClient(objs ...client.Object) client.WithWatch {
	return NewClientBuilder().WithObjects(objs...).Build()
}
