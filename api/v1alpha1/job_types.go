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
	// +kubebuilder:validation:MinItems=1
	Command []string `json:"command"`
	// ReleaseRef pins the job to one release; empty follows production.
	// +optional
	ReleaseRef *ObjectRef `json:"releaseRef,omitempty"`
}

// JobSpec is the desired state of a Job. Type is a discriminator: exactly
// the member it names is set.
//
// +kubebuilder:validation:XValidation:rule="(self.type == 'http') == has(self.http)",message="http is required when type is http and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="(self.type == 'command') == has(self.command)",message="command is required when type is command and forbidden otherwise"
type JobSpec struct {
	// ID is the Postgres job ID (job_...).
	ID         string    `json:"id"`
	ProjectRef ObjectRef `json:"projectRef"`
	Type       JobType   `json:"type"`
	// Schedule is a five-field cron (minute hour day-of-month month
	// day-of-week; numbers, *, ranges, steps, lists, month and weekday
	// names, ? in the day fields) or a macro (@hourly, @daily, @midnight,
	// @weekly, @monthly, @yearly, @annually); empty for an on-demand
	// script. The pattern checks each field's syntax and bounds; it cannot
	// see an inverted range such as 30-5.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^(|@(yearly|annually|monthly|weekly|daily|midnight|hourly)|((\*|([0-5]?[0-9])(-([0-5]?[0-9]))?)(/[1-9][0-9]?)?(,(\*|([0-5]?[0-9])(-([0-5]?[0-9]))?)(/[1-9][0-9]?)?)*)[ \t]+((\*|([01]?[0-9]|2[0-3])(-([01]?[0-9]|2[0-3]))?)(/[1-9][0-9]?)?(,(\*|([01]?[0-9]|2[0-3])(-([01]?[0-9]|2[0-3]))?)(/[1-9][0-9]?)?)*)[ \t]+(\?|(\*|(0?[1-9]|[12][0-9]|3[01])(-(0?[1-9]|[12][0-9]|3[01]))?)(/[1-9][0-9]?)?(,(\*|(0?[1-9]|[12][0-9]|3[01])(-(0?[1-9]|[12][0-9]|3[01]))?)(/[1-9][0-9]?)?)*)[ \t]+((\*|(0?[1-9]|1[0-2]|(?i:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec))(-(0?[1-9]|1[0-2]|(?i:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)))?)(/[1-9][0-9]?)?(,(\*|(0?[1-9]|1[0-2]|(?i:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec))(-(0?[1-9]|1[0-2]|(?i:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)))?)(/[1-9][0-9]?)?)*)[ \t]+(\?|(\*|([0-7]|(?i:sun|mon|tue|wed|thu|fri|sat))(-([0-7]|(?i:sun|mon|tue|wed|thu|fri|sat)))?)(/[1-9][0-9]?)?(,(\*|([0-7]|(?i:sun|mon|tue|wed|thu|fri|sat))(-([0-7]|(?i:sun|mon|tue|wed|thu|fri|sat)))?)(/[1-9][0-9]?)?)*))$`
	Schedule string `json:"schedule,omitempty"`
	// TimeZone is an IANA name.
	// +kubebuilder:default=UTC
	TimeZone string `json:"timeZone,omitempty"`
	// +optional
	HTTP *HTTPJob `json:"http,omitempty"`
	// +optional
	Command *CommandJob `json:"command,omitempty"`
	// +kubebuilder:validation:Minimum=1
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
// +kubebuilder:resource:shortName=pjob,categories=ployd
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Suspend",type=boolean,JSONPath=`.spec.suspend`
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
