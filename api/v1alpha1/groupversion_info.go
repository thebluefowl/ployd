// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package v1alpha1 holds the CRD types of the ployd.dev API group.
//
// Shared contract (WP-0C), stubbed for WP-01: field names and meanings
// here are fixed once approved; WP-01 adds CEL validation, webhooks, CRD
// YAML and generated clients, and may add optional fields.
//
// Postgres is the source of truth. The operator's outbox reconciler
// projects Postgres rows into these objects and mirrors status back; a CR
// edited by hand is put back on the next reconcile unless it carries the
// ployd.dev/paused annotation. Builds are Postgres rows, not CRs.
//
// +kubebuilder:object:generate=true
// +groupName=ployd.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group and version of these types.
	GroupVersion = schema.GroupVersion{Group: "ployd.dev", Version: "v1alpha1"}

	// SchemeBuilder registers the types with a runtime.Scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme

	knownTypes []runtime.Object
)

// register is called from each type file's init.
func register(objs ...runtime.Object) { knownTypes = append(knownTypes, objs...) }

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, knownTypes...)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
