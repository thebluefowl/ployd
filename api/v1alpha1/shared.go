// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

// Labels every object Ployd creates carries (values are IDs).
const (
	LabelTeam        = "ployd.dev/team"
	LabelProject     = "ployd.dev/project"
	LabelEnvironment = "ployd.dev/environment"
	LabelRelease     = "ployd.dev/release"
	LabelManagedBy   = "app.kubernetes.io/managed-by"
	ManagedByValue   = "ployd"

	// AnnotationPaused stops the operator reconciling one object, for
	// debugging. Remove it and the object is put back to match Postgres.
	AnnotationPaused = "ployd.dev/paused"
	// LabelPinned marks a Release that garbage collection must keep. It is
	// a label, not a spec field, because Release specs are immutable.
	LabelPinned = "ployd.dev/pinned"
)

// ObjectRef names another Ployd object in the same namespace.
type ObjectRef struct {
	// Name of the object.
	Name string `json:"name"`
}

// Common condition types on Ployd objects' status.
const (
	ConditionReady = "Ready"
)

// LabelDomain is the domain ID on a Domain CR and the objects it owns
// (WP-17).
const LabelDomain = "ployd.dev/domain"

// LabelHTTPRoutes marks a namespace whose HTTPRoutes may attach to the
// Gateway's hostname-less HTTP listener (custom domains' ACME challenge and
// redirect): the team namespaces and the control-plane namespace, which
// holds the redirect route and carries no team label.
const LabelHTTPRoutes = "ployd.dev/http-routes"
