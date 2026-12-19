// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EnvironmentKind is production or preview.
// +kubebuilder:validation:Enum=production;preview
type EnvironmentKind string

const (
	EnvironmentProduction EnvironmentKind = "production"
	EnvironmentPreview    EnvironmentKind = "preview"
)

// EnvironmentPhase is where an environment stands.
// +kubebuilder:validation:Enum=Building;Running;Sleeping;Waking;Queued;Failed
type EnvironmentPhase string

const (
	PhaseBuilding EnvironmentPhase = "Building"
	PhaseRunning  EnvironmentPhase = "Running"
	PhaseSleeping EnvironmentPhase = "Sleeping"
	PhaseWaking   EnvironmentPhase = "Waking"
	PhaseQueued   EnvironmentPhase = "Queued"
	PhaseFailed   EnvironmentPhase = "Failed"
)

// GitRef is what an environment follows: a branch, or a pull request.
type GitRef struct {
	// +optional
	Branch string `json:"branch,omitempty"`
	// +optional
	PullRequest int32 `json:"pullRequest,omitempty"`
}

// EnvironmentSpec is the desired state of an Environment.
type EnvironmentSpec struct {
	// ID is the Postgres environment ID (env_...).
	ID         string          `json:"id"`
	ProjectRef ObjectRef       `json:"projectRef"`
	Kind       EnvironmentKind `json:"kind"`
	// +optional
	Ref GitRef `json:"ref,omitempty"`
	// Hostnames this environment answers on: its generated hostname first,
	// then active custom domains.
	// Each is an RFC 1123 DNS name, lowercase.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`
	Hostnames []string `json:"hostnames"`
	// ReleaseRef is the Release to run. Changing it is a deploy or rollback.
	// +optional
	ReleaseRef *ObjectRef `json:"releaseRef,omitempty"`
	// Asleep is the desired state of a server-app preview: true scales it
	// to zero. Production environments never sleep.
	// +optional
	Asleep bool `json:"asleep,omitempty"`
	// Protected requires a team member's session or a share link
	// (previews default to true: UC5, decided 2026-12-08).
	// +optional
	Protected bool `json:"protected,omitempty"`
	// Database is the environment's database kind ("sqlite", WP-21): the
	// app runs one pod (a StatefulSet) with its SQLite file replicated to
	// object storage.
	// +kubebuilder:validation:Enum=sqlite
	// +optional
	Database string `json:"database,omitempty"`
	// DatabaseSeedFrom, on a preview, is the production environment whose
	// database a new preview starts from (empty: an empty database).
	// +optional
	DatabaseSeedFrom string `json:"databaseSeedFrom,omitempty"`
	// DatabaseRestoreTo asks for the database to be restored to this time;
	// the operator clears it once the restore ran.
	// +optional
	DatabaseRestoreTo *metav1.Time `json:"databaseRestoreTo,omitempty"`
}

// EnvironmentStatus is the observed state of an Environment.
type EnvironmentStatus struct {
	// +optional
	Phase EnvironmentPhase `json:"phase,omitempty"`
	// CurrentRelease is the Release actually serving (it lags ReleaseRef
	// during a rollout).
	// +optional
	CurrentRelease string `json:"currentRelease,omitempty"`
	// ManifestKey is the SPA manifest of CurrentRelease
	// (manifests/<release-id>.json); empty for server apps. Added by WP-04.
	// +optional
	ManifestKey string `json:"manifestKey,omitempty"`
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	// +optional
	LastRequestTime *metav1.Time `json:"lastRequestTime,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Environment is production, or one preview (branch or PR), of a Project.
// It owns a Deployment, Service and HTTPRoute for server apps, or an SPA
// manifest pointer.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=penv,categories=ployd
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Release",type=string,JSONPath=`.status.currentRelease`
type Environment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EnvironmentSpec   `json:"spec"`
	Status EnvironmentStatus `json:"status,omitempty"`
}

// EnvironmentList is a list of Environments.
//
// +kubebuilder:object:root=true
type EnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Environment `json:"items"`
}

func init() { register(&Environment{}, &EnvironmentList{}) }
