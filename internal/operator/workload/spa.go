// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// SPA is the spa driver: an SPA has no pods of its own. ployd-edge serves
// its manifest, so the environment needs only an HTTPRoute to the edge
// Service (in the Gateway namespace) and the team's ReferenceGrant that
// allows it. It is ready as soon as the release records a manifest.
type SPA struct {
	// EdgeNamespace, EdgeService and EdgePort name the ployd-edge Service.
	EdgeNamespace string
	EdgeService   string
	EdgePort      int64
}

// Type implements Driver.
func (SPA) Type() v1alpha1.WorkloadType { return v1alpha1.WorkloadSPA }

// Kinds implements Driver.
func (SPA) Kinds() []client.Object { return []client.Object{Unstructured(HTTPRouteGVK, "", "")} }

// Render implements Driver: the ReferenceGrant and the HTTPRoute, or
// nothing when the environment has no route.
func (d SPA) Render(in Input) ([]client.Object, error) {
	if in.Route == nil || len(in.Route.Hostnames) == 0 {
		return nil, nil
	}
	env := in.Environment
	return []client.Object{
		ReferenceGrant(d.EdgeNamespace, d.EdgeService, env.Namespace, in.TeamID),
		HTTPRoute(in, in.Route, Backend{Namespace: d.EdgeNamespace, Name: d.EdgeService, Port: d.EdgePort}, 0),
	}, nil
}

// Ready implements Driver: an SPA serves once its manifest is recorded.
func (SPA) Ready(in Input, _ Live) Readiness {
	if in.Release == nil || in.Release.Spec.Workload.SPA == nil || in.Release.Spec.Workload.SPA.ManifestKey == "" {
		return Readiness{Message: "the release records no manifest"}
	}
	return Readiness{Ready: true, Message: "serving " + in.Release.Spec.Workload.SPA.ManifestKey}
}

// Endpoints implements Driver: the shared edge Service.
func (d SPA) Endpoints(Input) []Endpoint {
	return []Endpoint{{Namespace: d.EdgeNamespace, Name: d.EdgeService, Port: int32(min(max(d.EdgePort, 0), 65535))}} //nolint:gosec // bounded
}
