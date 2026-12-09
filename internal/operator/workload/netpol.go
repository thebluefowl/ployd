// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// NetworkRules is the network policy of team namespaces (main.md "Security
// and isolation"): default deny both ways, then
//
//   - in: from the Gateway's proxy namespace (Envoy), from ployd-system
//     (ployd-edge's wake proxy, the operator's in-flight polling) and from
//     the team's own pods;
//   - out: DNS (kube-dns), the team's own pods, and the internet: every
//     address except private, shared, link-local and loopback ranges, which
//     hold every pod, Service, node and the Kubernetes API, so Loki,
//     Prometheus, the registry, SeaweedFS, Postgres, BuildKit and the API
//     server are unreachable.
//
// Policies select pods and namespaces by the kubernetes.io/metadata.name
// label, which the API server sets on every namespace.
type NetworkRules struct {
	// IngressNamespaces may open connections to app pods (Envoy Gateway's
	// proxies, ployd-system).
	IngressNamespaces []string
	// DNSNamespace and DNSLabels select the cluster DNS pods (kube-system,
	// k8s-app=kube-dns).
	DNSNamespace string
	DNSLabels    map[string]string
	// BlockedCIDRs are never reachable as "internet" (default
	// DefaultBlockedCIDRs). Add the cluster's pod, Service and node ranges
	// when they are public addresses.
	BlockedCIDRs []string
}

// DefaultBlockedCIDRs are the ranges app pods never reach as "internet":
// RFC 1918, carrier-grade NAT (100.64/10), link-local (169.254/16, with the
// cloud metadata address), loopback, and their IPv6 counterparts.
var DefaultBlockedCIDRs = []string{
	"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16", "127.0.0.0/8", "0.0.0.0/8",
	"fc00::/7", "fe80::/10", "::1/128",
}

// Names of the team-namespace NetworkPolicies.
const (
	PolicyDefaultDeny = "ployd-default-deny"
	PolicyAllow       = "ployd-allow"
)

// NetworkPolicies returns the team namespace's policies.
func (r NetworkRules) NetworkPolicies(namespace, teamID string) []*networkingv1.NetworkPolicy {
	lbl := map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue}
	if teamID != "" {
		lbl[v1alpha1.LabelTeam] = teamID
	}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: lbl}
	}
	tm := metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}
	both := []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
	deny := &networkingv1.NetworkPolicy{TypeMeta: tm, ObjectMeta: meta(PolicyDefaultDeny),
		Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{}, PolicyTypes: both}}

	samePods := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	from := []networkingv1.NetworkPolicyPeer{samePods}
	for _, ns := range r.IngressNamespaces {
		from = append(from, nsPeer(ns, nil))
	}
	dnsNS := r.DNSNamespace
	if dnsNS == "" {
		dnsNS = "kube-system"
	}
	dnsLabels := r.DNSLabels
	if dnsLabels == nil {
		dnsLabels = map[string]string{"k8s-app": "kube-dns"}
	}
	blocked := r.BlockedCIDRs
	if len(blocked) == 0 {
		blocked = DefaultBlockedCIDRs
	}
	var v4, v6 []string
	for _, c := range blocked {
		if isV6(c) {
			v6 = append(v6, c)
		} else {
			v4 = append(v4, c)
		}
	}
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(53)
	allow := &networkingv1.NetworkPolicy{TypeMeta: tm, ObjectMeta: meta(PolicyAllow),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: both,
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: from}},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{To: []networkingv1.NetworkPolicyPeer{nsPeer(dnsNS, dnsLabels)},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}}},
				{To: []networkingv1.NetworkPolicyPeer{samePods}},
				{To: []networkingv1.NetworkPolicyPeer{
					{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: v4}},
					{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: v6}},
				}},
			},
		}}
	return []*networkingv1.NetworkPolicy{deny, allow}
}

func nsPeer(ns string, pods map[string]string) networkingv1.NetworkPolicyPeer {
	p := networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
		MatchLabels: map[string]string{corev1.LabelMetadataName: ns}}}
	if pods != nil {
		p.PodSelector = &metav1.LabelSelector{MatchLabels: pods}
	}
	return p
}

func isV6(cidr string) bool {
	for _, c := range cidr {
		if c == ':' {
			return true
		}
	}
	return false
}
