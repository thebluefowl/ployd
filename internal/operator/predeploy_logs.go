// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"io"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubePodLogs is PodLogs over the API server's pod log endpoint: the
// newest pod of the Job, its Container (PreContainer when empty; command
// jobs read JobContainer).
type KubePodLogs struct {
	Client    kubernetes.Interface
	Container string
}

// JobOutput implements PodLogs.
func (k KubePodLogs) JobOutput(ctx context.Context, namespace, job string, limitBytes int64) ([]byte, *int32, error) {
	pods, err := k.Client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + job})
	if err != nil {
		return nil, nil, err
	}
	if len(pods.Items) == 0 {
		return nil, nil, nil
	}
	sort.Slice(pods.Items, func(i, j int) bool {
		return pods.Items[i].CreationTimestamp.After(pods.Items[j].CreationTimestamp.Time)
	})
	pod := pods.Items[0]
	container := k.Container
	if container == "" {
		container = PreContainer
	}
	var exit *int32
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == container && cs.State.Terminated != nil {
			c := cs.State.Terminated.ExitCode
			exit = &c
		}
	}
	rc, err := k.Client.CoreV1().Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container,
		LimitBytes: &limitBytes}).Stream(ctx)
	if err != nil {
		return nil, exit, err
	}
	defer func() { _ = rc.Close() }()
	out, err := io.ReadAll(io.LimitReader(rc, limitBytes))
	return out, exit, err
}
