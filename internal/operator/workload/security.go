// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import corev1 "k8s.io/api/core/v1"

// Team namespaces enforce the PodSecurity "restricted" profile (WP-18 d,
// internal/operator/teamns.go), so every pod Ployd renders there runs as
// a non-root user with the runtime's default seccomp profile, every
// capability dropped and no privilege escalation.

// AppUID is the user (and group) app containers run as. Next.js images
// already say USER 1000:1000 (internal/build/image); Railpack images say
// nothing and would run as root, which "restricted" refuses, so the pod
// names the user.
const AppUID int64 = 1000

// RestrictedPod is the pod-level security context of an app pod. FSGroup
// lets the app write to volumes it is given.
func RestrictedPod() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot: ptr(true), RunAsUser: ptr(AppUID), RunAsGroup: ptr(AppUID), FSGroup: ptr(AppUID),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// RestrictedContainer is the container-level security context of an app
// container.
func RestrictedContainer() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             ptr(true),
		AllowPrivilegeEscalation: ptr(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// HomeEnv gives the non-root user a writable home: a Railpack image has no
// user 1000, so HOME would be "/", where npm cannot write its logs.
var HomeEnv = corev1.EnvVar{Name: "HOME", Value: "/tmp"}
