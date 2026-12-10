// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DomainSpec is the desired state of a custom Domain.
type DomainSpec struct {
	// ID is the Postgres domain ID (dom_...).
	ID             string    `json:"id"`
	ProjectRef     ObjectRef `json:"projectRef"`
	EnvironmentRef ObjectRef `json:"environmentRef"`
	// Hostname, lowercase. Unique across the install (checked by the API).
	// An RFC 1123 DNS name of at least two labels, lowercase.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+$`
	Hostname string `json:"hostname"`
	// OwnershipToken is the value expected in the TXT record
	// _ployd-challenge.<hostname>.
	OwnershipToken string `json:"ownershipToken"`
	// Verification is what ployd-api's DNS check found (WP-17): the
	// operator asks for a certificate and attaches a listener only once
	// it is Verified. Empty means PendingDNS.
	// +optional
	Verification DomainVerification `json:"verification,omitempty"`
	// VerificationMessage says why a check failed.
	// +optional
	VerificationMessage string `json:"verificationMessage,omitempty"`
}

// DomainVerification is the result of ployd-api's DNS and TXT check.
// +kubebuilder:validation:Enum=PendingDNS;PendingOwnership;Verified;Failed
type DomainVerification string

// The DNS check results.
const (
	VerificationPendingDNS       DomainVerification = "PendingDNS"
	VerificationPendingOwnership DomainVerification = "PendingOwnership"
	VerificationVerified         DomainVerification = "Verified"
	VerificationFailed           DomainVerification = "Failed"
)

// DomainPhase mirrors the API's Domain.state.
// +kubebuilder:validation:Enum=PendingDNS;PendingOwnership;PendingCertificate;Active;Error
type DomainPhase string

// The Domain phases.
const (
	DomainPendingDNS         DomainPhase = "PendingDNS"
	DomainPendingOwnership   DomainPhase = "PendingOwnership"
	DomainPendingCertificate DomainPhase = "PendingCertificate"
	DomainActive             DomainPhase = "Active"
	DomainError              DomainPhase = "Error"
)

// DomainStatus is the observed state of a Domain.
type DomainStatus struct {
	// +optional
	Phase DomainPhase `json:"phase,omitempty"`
	// +optional
	LastCheckTime *metav1.Time `json:"lastCheckTime,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Domain is a custom hostname for an Environment. It owns a Certificate and
// its hostname on the Environment's HTTPRoute, added only once DNS,
// ownership and the certificate are all good.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=pdom,categories=ployd
// +kubebuilder:printcolumn:name="Hostname",type=string,JSONPath=`.spec.hostname`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
type Domain struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DomainSpec   `json:"spec"`
	Status DomainStatus `json:"status,omitempty"`
}

// DomainList is a list of Domains.
//
// +kubebuilder:object:root=true
type DomainList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Domain `json:"items"`
}

func init() { register(&Domain{}, &DomainList{}) }
