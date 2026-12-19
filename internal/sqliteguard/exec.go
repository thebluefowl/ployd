// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package sqliteguard

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
)

var parameterCodec = runtime.NewParameterCodec(scheme.Scheme)

func execOptions(container string, cmd []string) *corev1.PodExecOptions {
	return &corev1.PodExecOptions{Container: container, Command: cmd, Stdout: true, Stderr: true}
}
