// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// JobType is command or http.
// +kubebuilder:validation:Enum=command;http
type JobType string

const (
	JobCommand JobType = "command"
	JobHTTP    JobType = "http"
)

// HTTPJob is a request to the production app's in-cluster Service with
// Authorization: Bearer $CRON_SECRET. It needs no pod; ployd-api's
// scheduler runs it, and the operator only reflects it.
type HTTPJob struct {
	// +kubebuilder:validation:Pattern=`^/`
	Path string `json:"path"`
	// +kubebuilder:validation:Enum=GET;POST
	// +kubebuilder:default=GET
	Method string `json:"method,omitempty"`
}

// CommandJob runs a command on the production release's image, as a
// CronJob or Job (or by exec in the app pod for SQLite apps).
type CommandJob struct {
	Command []string `json:"command"`
	// ReleaseRef pins the job to one release; empty follows production.
	// +optional
	ReleaseRef *ObjectRef `json:"releaseRef,omitempty"`
}

// JobSpec is the desired state of a Job.
type JobSpec struct {
	// ID is the Postgres job ID (job_...).
	ID         string    `json:"id"`
	ProjectRef ObjectRef `json:"projectRef"`
	Type       JobType   `json:"type"`
	// Schedule is a five-field cron; empty for an on-demand script.
	// +optional
	Schedule string `json:"schedule,omitempty"`
	// TimeZone is an IANA name.
	// +kubebuilder:default=UTC
	TimeZone string `json:"timeZone,omitempty"`
	// +optional
	HTTP *HTTPJob `json:"http,omitempty"`
	// +optional
	Command *CommandJob `json:"command,omitempty"`
	// +kubebuilder:default=3600
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=5
	// +kubebuilder:default=1
	Retries int32 `json:"retries,omitempty"`
	// Suspend stops scheduled runs.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// JobStatus is the observed state of a Job. Run history lives in Postgres.
type JobStatus struct {
	// +optional
	LastScheduleTime *metav1.Time `json:"lastScheduleTime,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Job is a scheduled task or script of a Project. Command jobs own a
// CronJob or Job; HTTP jobs own nothing.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
type Job struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   JobSpec   `json:"spec"`
	Status JobStatus `json:"status,omitempty"`
}

// JobList is a list of Jobs.
//
// +kubebuilder:object:root=true
type JobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Job `json:"items"`
}

func init() { register(&Job{}, &JobList{}) }
