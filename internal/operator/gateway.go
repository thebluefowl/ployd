// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// The Gateway API and cert-manager kinds the operator writes. They are
// handled as unstructured objects so the operator needs neither module: the
// field names follow Gateway API v1.6 (what Envoy Gateway v1.10 bundles) and
// cert-manager v1.
var (
	GatewayGVK        = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway"}
	HTTPRouteGVK      = workload.HTTPRouteGVK
	ReferenceGrantGVK = workload.ReferenceGrantGVK
	CertificateGVK    = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
)

// GatewayConfig is the WP-08 part of the operator's configuration (chart
// values gateway.*).
type GatewayConfig struct {
	// Enabled makes the operator own the shared Gateway, the wildcard
	// Certificate and one HTTPRoute per SPA environment.
	Enabled bool
	// Namespace is ployd-system: where the Gateway, the Certificate and the
	// edge Service live.
	Namespace string
	// ClassName is the GatewayClass (Envoy Gateway's, "ployd").
	ClassName string
	// IssuerKind and Issuer name the cert-manager issuer of the wildcard
	// certificate (ClusterIssuer "ployd-dev-ca" on kind, the chart's ACME
	// DNS-01 Cloudflare issuer in production).
	IssuerKind string
	Issuer     string
	// EdgeService and EdgePort are the ployd-edge Service every SPA route
	// sends traffic to.
	EdgeService string
	EdgePort    int64
	// DomainIssuer and DomainIssuerKind issue custom-domain certificates
	// (WP-17: an ACME HTTP-01 ClusterIssuer in production, the dev CA on
	// kind); empty uses Issuer.
	DomainIssuer     string
	DomainIssuerKind string
}

// Fixed names of the shared objects.
const (
	GatewayName       = "ployd"
	CertificateName   = "ployd-wildcard"
	CertificateSecret = "ployd-wildcard-tls"
	RedirectRouteName = "ployd-https-redirect"
	listenerHTTP      = "http"
	listenerHTTPS     = "https"
	// ListenerDomainsHTTP is the Gateway's hostname-less HTTP listener:
	// custom domains' plain HTTP (redirected to HTTPS) and cert-manager's
	// HTTP-01 challenge routes attach to it (WP-17).
	ListenerDomainsHTTP = "http-domains"
)

// domains returns the wildcard domains the Gateway serves: the main domain
// and, when different, the preview domain.
func domains(cfg *v1alpha1.PloydConfig) []string {
	var out []string
	if cfg.Spec.MainDomain != "" {
		out = append(out, cfg.Spec.MainDomain)
	}
	if d := cfg.Spec.PreviewDomain; d != "" && d != cfg.Spec.MainDomain {
		out = append(out, d)
	}
	return out
}

func obj(gvk schema.GroupVersionKind, ns, name string, lbl map[string]string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(lbl)
	return u
}

func listenerName(base string, i int) string {
	if i == 0 {
		return base
	}
	return base + "-preview"
}

// gatewayObject is the shared Gateway: per domain, an HTTP listener (only
// the redirect route attaches) and an HTTPS listener on *.<domain> with the
// wildcard certificate, open to HTTPRoutes from team namespaces.
func gatewayObject(gc GatewayConfig, doms []string) *unstructured.Unstructured {
	var listeners []any
	for i, d := range doms {
		host := "*." + d
		listeners = append(listeners,
			map[string]any{
				"name": listenerName(listenerHTTP, i), "protocol": "HTTP", "port": int64(80), "hostname": host,
				"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Same"}},
			},
			map[string]any{
				"name": listenerName(listenerHTTPS, i), "protocol": "HTTPS", "port": int64(443), "hostname": host,
				"tls": map[string]any{"mode": "Terminate", "certificateRefs": []any{
					map[string]any{"group": "", "kind": "Secret", "name": CertificateSecret},
				}},
				"allowedRoutes": map[string]any{
					"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{
						"matchExpressions": []any{map[string]any{"key": v1alpha1.LabelTeam, "operator": "Exists"}},
					}},
					"kinds": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute"}},
				},
			})
	}
	listeners = append(listeners, map[string]any{
		"name": ListenerDomainsHTTP, "protocol": "HTTP", "port": int64(80),
		"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{
			"matchExpressions": []any{map[string]any{"key": v1alpha1.LabelHTTPRoutes, "operator": "Exists"}}}}},
	})
	return obj(GatewayGVK, gc.Namespace, GatewayName, labels("", "", "", ""), map[string]any{
		"gatewayClassName": gc.ClassName, "listeners": listeners,
		// Custom domains' HTTPS listeners come in ListenerSets from team
		// namespaces (WP-17), so the Gateway is not bound by its own
		// 64-listener limit.
		"allowedListeners": map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": teamSelector()}},
	})
}

// teamSelector selects the team namespaces.
func teamSelector() map[string]any {
	return map[string]any{"matchExpressions": []any{map[string]any{"key": v1alpha1.LabelTeam, "operator": "Exists"}}}
}

// certificateObject is the wildcard certificate for every Gateway domain.
func certificateObject(gc GatewayConfig, doms []string) *unstructured.Unstructured {
	var names []any
	for _, d := range doms {
		names = append(names, "*."+d)
	}
	return obj(CertificateGVK, gc.Namespace, CertificateName, labels("", "", "", ""), map[string]any{
		"secretName": CertificateSecret,
		"dnsNames":   names,
		"issuerRef":  map[string]any{"group": "cert-manager.io", "kind": gc.IssuerKind, "name": gc.Issuer},
		"privateKey": map[string]any{"algorithm": "ECDSA", "size": int64(256), "rotationPolicy": "Always"},
	})
}

// redirectRouteObject sends every plain-HTTP request to HTTPS.
func redirectRouteObject(gc GatewayConfig, doms []string) *unstructured.Unstructured {
	var parents []any
	for i := range doms {
		parents = append(parents, map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway",
			"name": GatewayName, "sectionName": listenerName(listenerHTTP, i)})
	}
	parents = append(parents, map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway",
		"name": GatewayName, "sectionName": ListenerDomainsHTTP})
	return obj(HTTPRouteGVK, gc.Namespace, RedirectRouteName, labels("", "", "", ""), map[string]any{
		"parentRefs": parents,
		"rules": []any{map[string]any{"filters": []any{map[string]any{
			"type":            "RequestRedirect",
			"requestRedirect": map[string]any{"scheme": "https", "statusCode": int64(301)},
		}}}},
	})
}

// routeHostnames keeps the hostnames the wildcard listeners can serve:
// exactly one label under a Gateway domain. Custom domains get their own
// listeners and certificates later (Domain, WP-08 follow-up).
func routeHostnames(hosts, doms []string) []string {
	var out []string
	for _, h := range hosts {
		for _, d := range doms {
			if underDomain(h, d) {
				out = append(out, h)
				break
			}
		}
	}
	return out
}

// underDomain reports whether host is one DNS label under domain, the only
// names a *.<domain> certificate covers.
func underDomain(host, domain string) bool {
	label, ok := strings.CutSuffix(host, "."+domain)
	return ok && label != "" && !strings.Contains(label, ".")
}

// sectionsFor picks the HTTPS listeners (by domain index) the hostnames
// attach to.
func sectionsFor(hosts, doms []string) []int {
	seen := map[int]bool{}
	var parents []int
	for _, h := range hosts {
		for i, d := range doms {
			if underDomain(h, d) && !seen[i] {
				seen[i] = true
				parents = append(parents, i)
			}
		}
	}
	return parents
}

// routeFor is the environment's attachment to the shared Gateway: its
// hostnames under a Gateway domain and the HTTPS listeners they need, plus
// its active custom domains (Environment.spec.hostnames after the first,
// outside every Gateway domain), each on the HTTPS listener of its own
// ListenerSet in the route's namespace; nil when the operator does not
// manage the Gateway or no hostname qualifies.
func routeFor(gc GatewayConfig, hostnames, doms []string) *workload.Route {
	hosts := routeHostnames(hostnames, doms)
	var custom []string
	if len(hostnames) > 1 {
		for _, h := range hostnames[1:] {
			if len(routeHostnames([]string{h}, doms)) == 0 {
				custom = append(custom, h)
			}
		}
	}
	if !gc.Enabled || len(hosts)+len(custom) == 0 {
		return nil
	}
	r := &workload.Route{Hostnames: append(hosts, custom...)}
	for _, i := range sectionsFor(hosts, doms) {
		r.Parents = append(r.Parents, workload.ParentRef{Namespace: gc.Namespace, Name: GatewayName,
			SectionName: listenerName(listenerHTTPS, i)})
	}
	for _, h := range custom {
		r.Parents = append(r.Parents, workload.ParentRef{Kind: "ListenerSet", Name: DomainObjectName(h),
			SectionName: domainListener})
	}
	return r
}
