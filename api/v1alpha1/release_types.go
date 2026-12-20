// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// WorkloadType is the Release workload discriminator. v1 has spa,
// node-server, worker, image, manifests and helm; stateful is reserved and
// is added without changing deploy, rollback, promote or routing.
// +kubebuilder:validation:Enum=spa;node-server;worker;image;manifests;helm
type WorkloadType string

const (
	WorkloadSPA        WorkloadType = "spa"
	WorkloadNodeServer WorkloadType = "node-server"
	WorkloadWorker     WorkloadType = "worker"
	WorkloadImage      WorkloadType = "image"
	WorkloadManifests  WorkloadType = "manifests"
	WorkloadHelm       WorkloadType = "helm"
)

// ReleaseSource says how a Release came about.
// +kubebuilder:validation:Enum=deploy;rollback;promote
type ReleaseSource string

const (
	SourceDeploy   ReleaseSource = "deploy"
	SourceRollback ReleaseSource = "rollback"
	SourcePromote  ReleaseSource = "promote"
)

// SPAWorkload is a static app served by ployd-edge from object storage.
type SPAWorkload struct {
	// ManifestKey is the object key of the release manifest,
	// manifests/<release-id>.json (contracts/manifest.schema.json).
	// +kubebuilder:validation:MinLength=1
	ManifestKey string `json:"manifestKey"`
}

// NodeServerWorkload is a Node.js server run as a Deployment.
type NodeServerWorkload struct {
	// Image by digest.
	// +kubebuilder:validation:Pattern=`@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`
	// +optional
	Command []string `json:"command,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=3000
	Port int32 `json:"port,omitempty"`
	// HealthPath for readiness; empty means a TCP check.
	// +optional
	HealthPath string `json:"healthPath,omitempty"`
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
	// RouteTimeoutSeconds for the Gateway and the edge.
	// +optional
	RouteTimeoutSeconds int32 `json:"routeTimeoutSeconds,omitempty"`
	// StaticMounts are paths ployd-edge serves from object storage instead
	// of the pods (Next.js _next/static).
	// +optional
	StaticMounts []StaticMount `json:"staticMounts,omitempty"`
}

// WorkerWorkload is a long-running process with no HTTP port (a queue
// consumer): a Deployment with no Service or route.
type WorkerWorkload struct {
	// Image by digest.
	// +kubebuilder:validation:Pattern=`@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`
	// +optional
	Command []string `json:"command,omitempty"`
	// Replicas overrides the environment's replica count (ployd.toml
	// [worker] replicas); 0 keeps it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas int32 `json:"replicas,omitempty"`
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
}

// ImageWorkload is a prebuilt container image run as a server.
type ImageWorkload struct {
	// Image by digest: a tag in ployd.toml is resolved to its digest when
	// the release is made.
	// +kubebuilder:validation:Pattern=`@sha256:[0-9a-f]{64}$`
	Image string `json:"image"`
	// +optional
	Command []string `json:"command,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=3000
	Port int32 `json:"port,omitempty"`
	// HealthPath for readiness; empty means a TCP check.
	// +optional
	HealthPath string `json:"healthPath,omitempty"`
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
	// RouteTimeoutSeconds for the Gateway and the edge.
	// +optional
	RouteTimeoutSeconds int32 `json:"routeTimeoutSeconds,omitempty"`
}

// BundleWorkload is a rendered bundle of Kubernetes objects (workload types
// manifests and helm): the build renders the repo's YAML, Kustomize or Helm
// chart into one document in object storage, and the operator applies it to
// the team namespace.
type BundleWorkload struct {
	// BundleKey is the bundle's object-storage key, content-addressed.
	// +kubebuilder:validation:Pattern=`^bundles/[0-9a-f]{64}\.yaml$`
	BundleKey string `json:"bundleKey"`
	// Digest is the bundle's sha256, checked before anything is applied.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest"`
	// Expose names the Service the environment's hostnames route to; nil
	// means no route.
	// +optional
	Expose *BundleExpose `json:"expose,omitempty"`
}

// BundleExpose is the Service of a bundle that takes HTTP traffic.
type BundleExpose struct {
	// Service is a Service in the bundle.
	Service string `json:"service"`
	// Port is one of the Service's ports.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// StaticMount maps a path prefix to a manifest of files.
type StaticMount struct {
	PathPrefix  string `json:"pathPrefix"`
	ManifestKey string `json:"manifestKey"`
}

// Workload is a discriminated union on Type: exactly the member named by
// Type is set.
//
// +kubebuilder:validation:XValidation:rule="(self.type == 'spa') == has(self.spa)",message="spa is required when type is spa and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'node-server') == has(self.nodeServer)",message="nodeServer is required when type is node-server and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'worker') == has(self.worker)",message="worker is required when type is worker and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'image') == has(self.image)",message="image is required when type is image and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'manifests') == has(self.manifests)",message="manifests is required when type is manifests and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'helm') == has(self.helm)",message="helm is required when type is helm and forbidden otherwise"
type Workload struct {
	Type WorkloadType `json:"type"`
	// +optional
	SPA *SPAWorkload `json:"spa,omitempty"`
	// +optional
	NodeServer *NodeServerWorkload `json:"nodeServer,omitempty"`
	// +optional
	Worker *WorkerWorkload `json:"worker,omitempty"`
	// +optional
	Image *ImageWorkload `json:"image,omitempty"`
	// +optional
	Manifests *BundleWorkload `json:"manifests,omitempty"`
	// +optional
	Helm *BundleWorkload `json:"helm,omitempty"`
}

// ReleaseSpec is immutable once created: every deploy makes a new Release.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Release spec is immutable: every deploy, rollback or promote creates a new Release"
type ReleaseSpec struct {
	// ID is the Postgres release ID (rel_...).
	ID             string    `json:"id"`
	ProjectRef     ObjectRef `json:"projectRef"`
	EnvironmentRef ObjectRef `json:"environmentRef"`
	// BuildID is the Postgres build that produced the artifact; empty for
	// workload types that skip the build.
	// +optional
	BuildID string `json:"buildId,omitempty"`
	// +optional
	CommitSHA string        `json:"commitSha,omitempty"`
	Source    ReleaseSource `json:"source"`
	Workload  Workload      `json:"workload"`
	// ResolvedConfig is ployd.toml merged with dashboard settings, as
	// deployed (contracts/ployd.schema.json shape).
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	ResolvedConfig *runtime.RawExtension `json:"resolvedConfig,omitempty"`
	// EnvSnapshotHash identifies the env values at release time. Rollback
	// keeps today's values and only warns when they differ (UC1, decided 2026-12-08).
	// +optional
	EnvSnapshotHash string `json:"envSnapshotHash,omitempty"`
	// EnvSecretRef names the per-Environment Secret holding runtime env.
	// +optional
	EnvSecretRef *ObjectRef `json:"envSecretRef,omitempty"`
}

// ReleaseStatus is the observed state of a Release.
type ReleaseStatus struct {
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Release is an immutable pointer record: an image digest or SPA manifest
// plus resolved config and env snapshot hash. It owns nothing. Pinned
// releases carry the ployd.dev/pinned label.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=prel,categories=ployd
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.workload.type`
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.source`
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.spec.commitSha`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Release struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ReleaseSpec   `json:"spec"`
	Status ReleaseStatus `json:"status,omitempty"`
}

// ReleaseList is a list of Releases.
//
// +kubebuilder:object:root=true
type ReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Release `json:"items"`
}

func init() { register(&Release{}, &ReleaseList{}) }
