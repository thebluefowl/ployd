// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Sidecars (WP-29) are a modifier of the drivers that run a pod, not a
// driver: they never change what a release is, only add containers to the
// pod its driver renders (a driver calls WithSidecars as its last step, so
// node-server, image, worker and stateful all get them, and the conformance
// suite covers them through those drivers). A sidecar shares the pod's
// network, so the main container reaches it on localhost.
//
// A sidecar is a regular container, or, with start_before, a native sidecar
// (an init container with restartPolicy Always) that has started, and passed
// its port check, before the main container starts. Every sidecar gets the
// restricted security context and nothing else: the Sidecar type has no
// field for privileges, host namespaces, host paths or volumes, and the pod
// the driver rendered already sets none.

// ErrBadSidecar is a sidecar the driver refuses to render.
var ErrBadSidecar = errors.New("workload: bad sidecar")

// WithSidecars adds the release's sidecars to the Deployment or StatefulSet
// in objs.
func WithSidecars(in Input, objs []client.Object) ([]client.Object, error) {
	if in.Release == nil || len(in.Release.Spec.Workload.Sidecars) == 0 {
		return objs, nil
	}
	var spec *corev1.PodSpec
	for _, o := range objs {
		switch v := o.(type) {
		case *appsv1.Deployment:
			spec = &v.Spec.Template.Spec
		case *appsv1.StatefulSet:
			spec = &v.Spec.Template.Spec
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("%w: the workload has no pod", ErrBadSidecar)
	}
	names := map[string]bool{}
	ports := map[int32]bool{}
	for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
		names[c.Name] = true
		for _, p := range c.Ports {
			ports[p.ContainerPort] = true
		}
	}
	for _, s := range in.Release.Spec.Workload.Sidecars {
		if names[s.Name] {
			return nil, fmt.Errorf("%w: name %q is already a container of the pod", ErrBadSidecar, s.Name)
		}
		names[s.Name] = true
		cpu, mem := s.CPU, s.Memory
		if cpu == "" {
			cpu = "50m"
		}
		if mem == "" {
			mem = "64Mi"
		}
		cq, err1 := resource.ParseQuantity(cpu)
		mq, err2 := resource.ParseQuantity(mem)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("%w: %s resources: %w", ErrBadSidecar, s.Name, err)
		}
		c := corev1.Container{
			Name: s.Name, Image: s.Image, Command: s.Command, Env: []corev1.EnvVar{HomeEnv},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: cq, corev1.ResourceMemory: mq},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: mq}},
			SecurityContext:          RestrictedContainer(),
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		}
		for _, e := range s.Env {
			c.Env = append(c.Env, corev1.EnvVar{Name: e.Name, Value: e.Value})
		}
		for _, p := range s.Ports {
			if ports[p] {
				return nil, fmt.Errorf("%w: %s port %d is used by another container", ErrBadSidecar, s.Name, p)
			}
			ports[p] = true
			c.Ports = append(c.Ports, corev1.ContainerPort{ContainerPort: p, Protocol: corev1.ProtocolTCP})
		}
		if !s.StartBefore {
			spec.Containers = append(spec.Containers, c)
			continue
		}
		c.RestartPolicy = ptr(corev1.ContainerRestartPolicyAlways)
		if len(s.Ports) > 0 {
			// The main container starts once this passes.
			c.StartupProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromInt32(s.Ports[0])}}, PeriodSeconds: 1, FailureThreshold: 60}
		}
		spec.InitContainers = append(spec.InitContainers, c)
	}
	return objs, nil
}
