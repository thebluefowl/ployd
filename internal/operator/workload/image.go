// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// Image is the image driver (WP-29): a prebuilt container image run like a
// node-server app (Deployment, Service, route, HPA, preview sleep and
// wake). It has no build output beyond the digest and no Next.js static
// mounts.
type Image struct{ NodeServer }

// Type implements Driver.
func (Image) Type() v1alpha1.WorkloadType { return v1alpha1.WorkloadImage }

// Render implements Driver: node-server's objects for the release's image.
func (d Image) Render(in Input) ([]client.Object, error) {
	if in.Release == nil || in.Release.Spec.Workload.Image == nil || in.Release.Spec.Workload.Image.Image == "" {
		return nil, ErrNoImage
	}
	w := in.Release.Spec.Workload.Image
	rel := in.Release.DeepCopy()
	rel.Spec.Workload.NodeServer = &v1alpha1.NodeServerWorkload{Image: w.Image, Command: w.Command, Port: w.Port,
		HealthPath: w.HealthPath, TerminationGracePeriodSeconds: w.TerminationGracePeriodSeconds,
		RouteTimeoutSeconds: w.RouteTimeoutSeconds}
	in.Release = rel
	return d.NodeServer.Render(in)
}
