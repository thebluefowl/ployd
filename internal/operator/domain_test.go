// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// WP-17: an environment's custom domains attach to their own ListenerSets,
// its Ployd hostnames to the Gateway's wildcard listener.
func TestRouteForCustomDomains(t *testing.T) {
	gc := GatewayConfig{Enabled: true, Namespace: "ployd-system"}
	doms := []string{"apps.acme.com"}
	r := routeFor(gc, []string{"web.apps.acme.com", "www.acme.com", "acme.com"}, doms)
	if r == nil || len(r.Hostnames) != 3 || len(r.Parents) != 3 {
		t.Fatalf("route = %+v", r)
	}
	if r.Parents[0] != (workload.ParentRef{Namespace: "ployd-system", Name: GatewayName, SectionName: "https"}) ||
		r.Parents[1] != (workload.ParentRef{Kind: "ListenerSet", Name: DomainObjectName("www.acme.com"), SectionName: "https"}) {
		t.Fatalf("parents = %+v", r.Parents)
	}
	// The environment's own hostname is never taken for a custom domain.
	if r := routeFor(gc, []string{"web.other.net"}, doms); r != nil {
		t.Fatalf("own hostname outside the domains: %+v", r)
	}
	u := workload.HTTPRoute(workload.Input{Environment: &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{
		Namespace: "ployd-t-acme", Name: "env-1"}}}, r, workload.Backend{Name: "svc", Port: 80}, 0)
	parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
	ls := parents[1].(map[string]any)
	if ls["kind"] != "ListenerSet" || ls["namespace"] != nil || parents[0].(map[string]any)["kind"] != "Gateway" {
		t.Fatalf("parentRefs = %v", parents)
	}
	if DomainObjectName("www.acme.com") == DomainObjectName("acme.com") || len(DomainObjectName("x.y")) > 63 {
		t.Fatal("DomainObjectName")
	}
}

func TestDomainObjects(t *testing.T) {
	gc := GatewayConfig{Namespace: "ployd-system", Issuer: "ployd-wild", IssuerKind: "ClusterIssuer"}
	d := &v1alpha1.Domain{ObjectMeta: metav1.ObjectMeta{Namespace: "ployd-t-acme", Name: "dom-1",
		Labels: map[string]string{v1alpha1.LabelTeam: "team_1", v1alpha1.LabelDomain: "dom_1"}},
		Spec: v1alpha1.DomainSpec{Hostname: "www.acme.com"}}
	cert := domainCertificate(gc, d)
	if n, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name"); n != "ployd-wild" {
		t.Fatalf("issuer falls back to the wildcard's: %v", cert.Object)
	}
	gc.DomainIssuer = "ployd-http01"
	cert = domainCertificate(gc, d)
	names, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
	issuer, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name")
	if len(names) != 1 || names[0] != "www.acme.com" || issuer != "ployd-http01" || cert.GetNamespace() != "ployd-t-acme" ||
		cert.GetLabels()[v1alpha1.LabelDomain] != "dom_1" {
		t.Fatalf("certificate = %v", cert.Object)
	}
	ls := domainListenerSet(gc, d)
	l, _, _ := unstructured.NestedSlice(ls.Object, "spec", "listeners")
	lst := l[0].(map[string]any)
	if lst["hostname"] != "www.acme.com" || lst["protocol"] != "HTTPS" || ls.GetName() != DomainObjectName("www.acme.com") {
		t.Fatalf("listenerset = %v", ls.Object)
	}
	if p, _, _ := unstructured.NestedString(ls.Object, "spec", "parentRef", "namespace"); p != "ployd-system" {
		t.Fatalf("parentRef = %v", ls.Object)
	}
	for in, want := range map[string]v1alpha1.DomainVerification{"pending_dns": "PendingDNS",
		"pending_ownership": "PendingOwnership", "verified": "Verified", "error": "Failed"} {
		if verificationOf(in) != want {
			t.Errorf("verificationOf(%s)", in)
		}
	}
}
