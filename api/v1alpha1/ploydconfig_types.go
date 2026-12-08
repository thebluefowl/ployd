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
	// Empty disables previews.
	// +optional
	MainDomain string `json:"mainDomain,omitempty"`
	// PreviewDomain, when set, hosts previews instead of MainDomain.
	// +optional
	PreviewDomain string `json:"previewDomain,omitempty"`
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
// +kubebuilder:resource:scope=Cluster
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
