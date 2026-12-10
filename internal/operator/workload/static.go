// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// The asset split of a node-server release (WP-15): the files its static
// mounts list (Next.js /_next/static/ and public/'s files, uploaded by
// ployd-sync) are served by ployd-edge from object storage, everything
// else by the app's pods. One HTTPRoute carries both: a rule sending the
// mounts' paths to the ployd-edge Service (the edge control server gives
// the edge the same mounts for the hostname) and the app's rule. Gateway
// API picks the most specific match, so the order does not matter.

// maxStaticMatches is an HTTPRoute rule's limit on matches.
const maxStaticMatches = 64

// staticRule is the HTTPRoute rule sending mounts to the edge, nil when
// there are none or no edge Service is configured.
func (d NodeServer) staticRule(mounts []v1alpha1.StaticMount) map[string]any {
	if d.EdgeService == "" || len(mounts) == 0 {
		return nil
	}
	var matches []any
	seen := map[string]bool{}
	for _, m := range mounts {
		p := m.PathPrefix
		if !strings.HasPrefix(p, "/") || p == "/" || seen[p] || len(matches) == maxStaticMatches {
			continue
		}
		seen[p] = true
		typ := "PathPrefix"
		if !strings.HasSuffix(p, "/") {
			// A file: only that path (PathPrefix "/robots.txt" would also
			// take "/robots.txt/x").
			typ = "Exact"
		} else {
			p = strings.TrimSuffix(p, "/")
		}
		matches = append(matches, map[string]any{"path": map[string]any{"type": typ, "value": p}})
	}
	if len(matches) == 0 {
		return nil
	}
	return map[string]any{"matches": matches, "backendRefs": []any{map[string]any{"group": "", "kind": "Service",
		"namespace": d.EdgeNamespace, "name": d.EdgeService, "port": d.EdgePort}}}
}

// withStatic adds the edge rule (and the team's ReferenceGrant that lets
// the route use the edge Service) to a node-server environment's objects.
func (d NodeServer) withStatic(in Input, ns *v1alpha1.NodeServerWorkload, objs []client.Object) []client.Object {
	rule := d.staticRule(ns.StaticMounts)
	if rule == nil {
		return objs
	}
	for _, o := range objs {
		u, ok := o.(*unstructured.Unstructured)
		if !ok || u.GroupVersionKind() != HTTPRouteGVK {
			continue
		}
		spec, _ := u.Object["spec"].(map[string]any)
		rules, _ := spec["rules"].([]any)
		spec["rules"] = append([]any{rule}, rules...)
		return append([]client.Object{ReferenceGrant(d.EdgeNamespace, d.EdgeService, in.Environment.Namespace, in.TeamID)}, objs...)
	}
	return objs
}
