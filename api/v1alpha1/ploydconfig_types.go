// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PloydConfigSpec holds install-wide settings. It is set from Helm values;
// the API mirrors install_settings into it, except PlatformAdmins, which
// only Helm or kubectl change.
type PloydConfigSpec struct {
	// PlatformAdmins are emails or GitHub logins. Never empty: the chart
	// and the API both refuse an empty list. There is no API that writes it.
	// +kubebuilder:validation:MinItems=1
	PlatformAdmins []string `json:"platformAdmins"`
	// MainDomain gives projects and previews hostnames (<project>.<domain>).
	// Empty disables previews. An RFC 1123 DNS name, lowercase.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^$|^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`
	MainDomain string `json:"mainDomain,omitempty"`
	// PreviewDomain, when set, hosts previews instead of MainDomain. An
	// RFC 1123 DNS name, lowercase.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^$|^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`
	PreviewDomain string `json:"previewDomain,omitempty"`
	// ImageRegistries are the registries (host, or host/path prefix) a
	// project may deploy prebuilt images from (workload type image). Empty
	// refuses every image deploy. Like PlatformAdmins, only Helm or kubectl
	// change it.
	// +optional
	ImageRegistries []string `json:"imageRegistries,omitempty"`
	// ChartRegistries are the OCI registries (host, or host/path prefix) a
	// helm project may pull a chart from. Empty refuses chart references;
	// charts inside the repo need no entry.
	// +optional
	ChartRegistries []string `json:"chartRegistries,omitempty"`
	// StorageClass of the volumes of stateful workloads; empty uses the
	// cluster's default StorageClass.
	// +optional
	StorageClass string `json:"storageClass,omitempty"`
	// MaxPreviews caps running server-app previews install-wide.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=10
	MaxPreviews int32 `json:"maxPreviews,omitempty"`
	// PreviewIdleMinutes before a preview sleeps.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=15
	PreviewIdleMinutes int32 `json:"previewIdleMinutes,omitempty"`
	// PreviewWhenFull: sleep the least-recently-used idle preview, or queue.
	// +kubebuilder:validation:Enum=sleep_lru;queue
	// +kubebuilder:default=sleep_lru
	PreviewWhenFull string `json:"previewWhenFull,omitempty"`
	// TeamQuota is the default limit of every team namespace (WP-18):
	// the operator renders it as the namespace's ResourceQuota and
	// LimitRange, with a team's own overrides (teams.quota) on top. Set
	// from the chart's ployd.teamQuota and from PATCH /install.
	// +optional
	TeamQuota *TeamQuotaSpec `json:"teamQuota,omitempty"`
	// Retention of history, in days (WP-18). Set from the chart's
	// ployd.retention and from PATCH /install.
	// +optional
	Retention *RetentionSpec `json:"retention,omitempty"`
	// Backup describes how the control-plane Postgres is backed up (WP-32).
	// Mirrored from the chart's backup values; with postgres.mode cnpg the
	// chart also renders the CloudNativePG backup objects from the same
	// values. Informational for the API and the admin area.
	// +optional
	Backup *BackupSpec `json:"backup,omitempty"`
	// ExternalSecrets lists the External Secrets Operator stores teams may
	// reference from env vars (WP-28). Only Helm or kubectl change it.
	// +optional
	ExternalSecrets *ExternalSecretsSpec `json:"externalSecrets,omitempty"`
}

// ExternalSecretsSpec is the External Secrets Operator (ESO) allowlist.
type ExternalSecretsSpec struct {
	// AllowedStores are the only stores an env var may reference; a store
	// not listed is refused by the API.
	// +optional
	// +listType=map
	// +listMapKey=name
	AllowedStores []ExternalSecretStore `json:"allowedStores,omitempty"`
}

// ExternalSecretStore names an ESO ClusterSecretStore, or a SecretStore in
// every team namespace.
type ExternalSecretStore struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Enum=ClusterSecretStore;SecretStore
	// +kubebuilder:default=ClusterSecretStore
	Kind string `json:"kind,omitempty"`
}

// TeamQuotaSpec limits one team namespace. Quantities are Kubernetes
// quantities ("8", "500m", "16Gi"); empty or zero means the built-in
// default.
type TeamQuotaSpec struct {
	// CPU is the namespace's total CPU requests (requests.cpu).
	// +optional
	CPU string `json:"cpu,omitempty"`
	// Memory is the namespace's total memory requests and limits
	// (requests.memory, limits.memory).
	// +optional
	Memory string `json:"memory,omitempty"`
	// Storage is the namespace's total PVC requests (requests.storage).
	// +optional
	Storage string `json:"storage,omitempty"`
	// Pods is the most pods the namespace may hold.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Pods int32 `json:"pods,omitempty"`
	// MaxReplicas is the pod ceiling of one environment.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxReplicas int32 `json:"maxReplicas,omitempty"`
	// BuildMinutes is the most build minutes a team may use in a calendar
	// month (UTC); at the limit new builds queue. Enforced by ployd-build
	// from the team's own override only (0: unlimited).
	// +optional
	// +kubebuilder:validation:Minimum=0
	BuildMinutes int32 `json:"buildMinutes,omitempty"`
	// ConcurrentBuilds is the most builds of the team running at once; the
	// rest queue (0: unlimited). Team override only, like BuildMinutes.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ConcurrentBuilds int32 `json:"concurrentBuilds,omitempty"`
	// DefaultCPURequest, DefaultMemoryRequest and DefaultMemoryLimit are
	// the LimitRange defaults of a container that names none.
	// +optional
	DefaultCPURequest string `json:"defaultCpuRequest,omitempty"`
	// +optional
	DefaultMemoryRequest string `json:"defaultMemoryRequest,omitempty"`
	// +optional
	DefaultMemoryLimit string `json:"defaultMemoryLimit,omitempty"`
}

// RetentionSpec is how long history is kept, in days; zero means the
// default (logs 14, metrics 30, build history 90, job runs 30).
type RetentionSpec struct {
	// +optional
	// +kubebuilder:validation:Minimum=0
	LogsDays int32 `json:"logsDays,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	MetricsDays int32 `json:"metricsDays,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	BuildHistoryDays int32 `json:"buildHistoryDays,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=0
	JobRunsDays int32 `json:"jobRunsDays,omitempty"`
}

// BackupSpec is the control-plane Postgres backup configuration: base
// backups on a schedule plus continuous WAL archiving to object storage.
type BackupSpec struct {
	// Enabled turns scheduled base backups and WAL archiving on.
	Enabled bool `json:"enabled"`
	// Schedule of base backups: a six-field cron expression with seconds
	// first, as CloudNativePG's ScheduledBackup reads it (e.g. "0 0 3 * * *").
	// +optional
	// +kubebuilder:validation:Pattern=`^(\S+\s+){5}\S+$`
	// +kubebuilder:default="0 0 3 * * *"
	Schedule string `json:"schedule,omitempty"`
	// Retention of base backups and WAL: a number and d (days), w (weeks)
	// or m (months), as CloudNativePG's retentionPolicy reads it.
	// +optional
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]*[dwm]$`
	// +kubebuilder:default="30d"
	Retention string `json:"retention,omitempty"`
	// ObjectStore is where backups are written.
	// +optional
	ObjectStore BackupObjectStore `json:"objectStore,omitempty"`
}

// BackupObjectStore names the backup destination.
type BackupObjectStore struct {
	// Path is the destination, s3://<bucket>/<prefix>.
	// +optional
	// +kubebuilder:validation:Pattern=`^$|^s3://[a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/.*)?$`
	Path string `json:"path,omitempty"`
}

// PloydConfigStatus is the observed state of the PloydConfig.
type PloydConfigStatus struct {
	// RunningPreviews counts server-app previews holding a cap slot.
	// +optional
	RunningPreviews int32 `json:"runningPreviews,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// PloydConfig is the one install-wide configuration object, named "ployd".
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=pcfg,categories=ployd
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'ployd'",message="the PloydConfig must be named ployd"
// +kubebuilder:printcolumn:name="Main domain",type=string,JSONPath=`.spec.mainDomain`
// +kubebuilder:printcolumn:name="Max previews",type=integer,JSONPath=`.spec.maxPreviews`
type PloydConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PloydConfigSpec   `json:"spec"`
	Status PloydConfigStatus `json:"status,omitempty"`
}

// PloydConfigList is a list of PloydConfigs.
//
// +kubebuilder:object:root=true
type PloydConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PloydConfig `json:"items"`
}

func init() { register(&PloydConfig{}, &PloydConfigList{}) }
