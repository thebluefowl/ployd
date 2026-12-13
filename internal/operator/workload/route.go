// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// Gateway API kinds, handled as unstructured objects so the operator needs
// no Gateway API module (field names follow Gateway API v1.6).
var (
	HTTPRouteGVK      = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}
	ReferenceGrantGVK = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "ReferenceGrant"}
)

// Unstructured returns an empty object of gvk named ns/name.
func Unstructured(gvk schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

// GeoCountryHeader is the client's country, set only by ployd-edge.
const GeoCountryHeader = "x-ployd-ip-country"

// Backend is a Service an HTTPRoute sends traffic to.
type Backend struct {
	// Namespace is "" for the route's own namespace.
	Namespace string
	Name      string
	Port      int64
}

// HTTPRoute is the environment's route: its hostnames, attached to the
// Gateway listeners in r.Parents, to one backend. It is named after the
// Environment and lives in its namespace.
func HTTPRoute(in Input, r *Route, b Backend, timeoutSeconds int32) *unstructured.Unstructured {
	var hs, parents []any
	for _, h := range r.Hostnames {
		hs = append(hs, h)
	}
	for _, p := range r.Parents {
		kind := p.Kind
		if kind == "" {
			kind = "Gateway"
		}
		ref := map[string]any{"group": "gateway.networking.k8s.io", "kind": kind, "name": p.Name, "sectionName": p.SectionName}
		if p.Namespace != "" {
			ref["namespace"] = p.Namespace
		}
		parents = append(parents, ref)
	}
	ref := map[string]any{"group": "", "kind": "Service", "name": b.Name, "port": b.Port}
	if b.Namespace != "" {
		ref["namespace"] = b.Namespace
	}
	// A client's own geo header never reaches the app: only ployd-edge sets
	// it, from its GeoIP database (WP-16, @ployd/functions' geolocation).
	rule := map[string]any{"backendRefs": []any{ref}, "filters": []any{map[string]any{
		"type": "RequestHeaderModifier", "requestHeaderModifier": map[string]any{"remove": []any{GeoCountryHeader}}}}}
	if timeoutSeconds > 0 {
		rule["timeouts"] = map[string]any{"request": durationString(timeoutSeconds)}
	}
	env := in.Environment
	u := Unstructured(HTTPRouteGVK, env.Namespace, env.Name)
	u.SetLabels(Labels(in, ""))
	u.Object["spec"] = map[string]any{"parentRefs": parents, "hostnames": hs, "rules": []any{rule}}
	return u
}

// ReferenceGrantName is the grant in the Gateway namespace that lets one
// team namespace's HTTPRoutes use a Service there (ployd-edge).
func ReferenceGrantName(teamNamespace string) string { return "edge-from-" + teamNamespace }

// ReferenceGrant lets HTTPRoutes in teamNamespace send traffic to service
// in ns.
func ReferenceGrant(ns, service, teamNamespace, teamID string) *unstructured.Unstructured {
	u := Unstructured(ReferenceGrantGVK, ns, ReferenceGrantName(teamNamespace))
	l := map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}
	if teamID != "" {
		l[v1alpha1.LabelTeam] = teamID
	}
	u.SetLabels(l)
	u.Object["spec"] = map[string]any{
		"from": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "namespace": teamNamespace}},
		"to":   []any{map[string]any{"group": "", "kind": "Service", "name": service}},
	}
	return u
}

func durationString(s int32) string { return strconv.Itoa(int(s)) + "s" }
