// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PreviewMode says which pushes get previews.
// +kubebuilder:validation:Enum=none;pr;branch
type PreviewMode string

const (
	PreviewNone   PreviewMode = "none"
	PreviewPR     PreviewMode = "pr"
	PreviewBranch PreviewMode = "branch"
)

// RepoRef is the GitHub repository a project deploys.
type RepoRef struct {
	Owner          string `json:"owner"`
	Name           string `json:"name"`
	InstallationID int64  `json:"installationId"`
}

// PreviewPolicy is the project's preview setting.
type PreviewPolicy struct {
	Mode PreviewMode `json:"mode"`
	// Branch that gets a preview when Mode is branch.
	// +optional
	Branch string `json:"branch,omitempty"`
}

// ProjectSpec is the desired state of a Project.
type ProjectSpec struct {
	// ID is the Postgres project ID (prj_...).
	ID string `json:"id"`
	// TeamID is the owning team (team_...).
	TeamID string `json:"teamId"`
	// DisplayName is the project's name for people.
	DisplayName string  `json:"displayName"`
	Repo        RepoRef `json:"repo"`
	// ProductionBranch is the branch that deploys to production.
	ProductionBranch string `json:"productionBranch"`
	// RootDirectory is the app's path inside the repo; "." for the root.
	// +kubebuilder:default="."
	RootDirectory string        `json:"rootDirectory,omitempty"`
	Preview       PreviewPolicy `json:"preview"`
	// AutoDeployPaused stops pushes to the production branch deploying.
	// Set by a production rollback until someone resumes (UC1, decided 2026-12-08).
	// +optional
	AutoDeployPaused bool `json:"autoDeployPaused,omitempty"`
	// RuntimeMemoryMiB is the memory of each server-app pod.
	// +kubebuilder:default=512
	RuntimeMemoryMiB int32 `json:"runtimeMemoryMiB,omitempty"`
}

// ProjectStatus is the observed state of a Project.
type ProjectStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Project is one app from one GitHub repo, in its team's namespace. It owns
// its Environments, a ServiceAccount and a NetworkPolicy.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=pproj,categories=ployd
type Project struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ProjectSpec   `json:"spec"`
	Status ProjectStatus `json:"status,omitempty"`
}

// ProjectList is a list of Projects.
//
// +kubebuilder:object:root=true
type ProjectList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Project `json:"items"`
}

func init() { register(&Project{}, &ProjectList{}) }
