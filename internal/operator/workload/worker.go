// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// WorkerMinReadySeconds is how long a worker pod must stay up before it
// counts as available: a worker has no port to probe, so "running and not
// crash-looping for this long" is its readiness.
const WorkerMinReadySeconds = 10

// Worker is the worker driver (WP-29): a long-running process with no HTTP
// port, run as a Deployment with no Service, route, probe or HPA. A rollout
// is Ready once its pods have stayed up for WorkerMinReadySeconds, and
// Failed on a crash loop or the progress deadline (NodeServer.Ready judges
// the Deployment). Workers never sleep: a preview worker runs like
// production's, because nothing would wake it.
type Worker struct {
	// DefaultGraceSeconds is terminationGracePeriodSeconds when the release
	// sets none (default 30): the worker's time to finish after SIGTERM.
	DefaultGraceSeconds int64
	// CPURequest per pod, default 100m.
	CPURequest string
	// CrashLoopRestarts fails the rollout at once (default 3).
	CrashLoopRestarts int32
}

// Type implements Driver.
func (Worker) Type() v1alpha1.WorkloadType { return v1alpha1.WorkloadWorker }

// Kinds implements Driver: what a node-server environment may hold too, so
// a project that changes type is cleaned up.
func (Worker) Kinds() []client.Object { return NodeServer{}.Kinds() }

// Endpoints implements Driver: a worker takes no traffic.
func (Worker) Endpoints(Input) []Endpoint { return nil }

// Render implements Driver: the Deployment.
func (d Worker) Render(in Input) ([]client.Object, error) {
	if in.Release == nil || in.Release.Spec.Workload.Worker == nil || in.Release.Spec.Workload.Worker.Image == "" {
		return nil, ErrNoImage
	}
	w := in.Release.Spec.Workload.Worker
	env := in.Environment
	timeout := in.RolloutTimeoutSeconds
	if timeout <= 0 {
		timeout = 300
	}
	n := in.Scaling.Min
	if w.Replicas > 0 {
		n = w.Replicas
	}
	n = max(n, 1)
	grace := d.DefaultGraceSeconds
	if grace <= 0 {
		grace = 30
	}
	if w.TerminationGracePeriodSeconds != nil {
		grace = *w.TerminationGracePeriodSeconds
	}
	mem := in.MemoryMiB
	if mem <= 0 {
		mem = 512
	}
	cpu := d.CPURequest
	if cpu == "" {
		cpu = "100m"
	}
	c := corev1.Container{
		Name:    ContainerName,
		Image:   w.Image,
		Command: w.Command,
		Env:     []corev1.EnvVar{HomeEnv},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu),
				corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
			Limits: corev1.ResourceList{corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
		},
		SecurityContext:          RestrictedContainer(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	if in.EnvSecret != "" {
		c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: in.EnvSecret}}}}
	}
	podAnn := map[string]string{}
	if in.EnvHash != "" {
		podAnn[AnnotationEnvHash] = in.EnvHash
	}
	return WithSidecars(in, []client.Object{&appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name, Labels: Labels(in, "")},
		Spec: appsv1.DeploymentSpec{
			Replicas:        ptr(n),
			Selector:        &metav1.LabelSelector{MatchLabels: Selector(in)},
			MinReadySeconds: WorkerMinReadySeconds,
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxUnavailable: ptr(intstr.FromInt32(0)), MaxSurge: ptr(intstr.FromInt32(1))}},
			ProgressDeadlineSeconds: ptr(timeout),
			RevisionHistoryLimit:    ptr(int32(3)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: Labels(in, in.Release.Spec.ID), Annotations: podAnn},
				Spec: corev1.PodSpec{
					Containers:                    []corev1.Container{c},
					TerminationGracePeriodSeconds: ptr(grace),
					SecurityContext:               RestrictedPod(),
					AutomountServiceAccountToken:  ptr(false),
					EnableServiceLinks:            ptr(false),
				},
			},
		},
	}})
}

// Ready implements Driver.
func (d Worker) Ready(in Input, live Live) Readiness {
	r := NodeServer{CrashLoopRestarts: d.CrashLoopRestarts}.Ready(in, live)
	if r.Ready {
		r.Message = fmt.Sprintf("%s (up for %ds)", r.Message, WorkerMinReadySeconds)
	}
	return r
}
