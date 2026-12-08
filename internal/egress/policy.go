// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package egress

import (
	"fmt"
	"net/netip"
	"strings"
)

// Reason says why an address or URL was refused. The strings are shared
// with crates/egress and testdata/cases.json: do not rename them.
type Reason string

// Reasons, in the order the checks run.
const (
	ReasonMetadata      Reason = "metadata"
	ReasonCluster       Reason = "cluster"
	ReasonDenied        Reason = "denied_cidr"
	ReasonUnspecified   Reason = "unspecified"
	ReasonLoopback      Reason = "loopback"
	ReasonPrivate       Reason = "private"
	ReasonCGNAT         Reason = "cgnat"
	ReasonLinkLocal     Reason = "link_local"
	ReasonUniqueLocal   Reason = "unique_local"
	ReasonMulticast     Reason = "multicast"
	ReasonBroadcast     Reason = "broadcast"
	ReasonDocumentation Reason = "documentation"
	ReasonBenchmarking  Reason = "benchmarking"
	ReasonReserved      Reason = "reserved"
	ReasonInvalidHost   Reason = "invalid_host"
	ReasonScheme        Reason = "scheme"
	ReasonRedirectLimit Reason = "redirect_limit"
	ReasonNoAddresses   Reason = "no_addresses"
)

// DeniedError is returned for every refusal.
type DeniedError struct {
	Host   string     // the host as given, may be empty
	Addr   netip.Addr // the refused address, zero when not about one address
	Reason Reason
}

func (e *DeniedError) Error() string {
	switch {
	case e.Addr.IsValid() && e.Host != "":
		return fmt.Sprintf("egress: %s resolves to %s, refused (%s)", e.Host, e.Addr, e.Reason)
	case e.Addr.IsValid():
		return fmt.Sprintf("egress: address %s refused (%s)", e.Addr, e.Reason)
	default:
		return fmt.Sprintf("egress: %q refused (%s)", e.Host, e.Reason)
	}
}

// Policy is what may be called. The zero value refuses every special range
// and allows every public address.
type Policy struct {
	// ClusterCIDRs are the cluster's pod and service ranges (for example
	// 10.244.0.0/16 and 10.96.0.0/12). They are refused even when they are
	// public addresses.
	ClusterCIDRs []netip.Prefix
	// DenyCIDRs are further ranges an admin refuses.
	DenyCIDRs []netip.Prefix
	// AllowHosts are host names (or IP literals) that skip the range
	// checks: an admin's named internal hosts and a team's own project
	// Services. Matching ignores case and a trailing dot; an entry
	// "*.example.internal" matches any name below example.internal.
	AllowHosts []string
	// AllowHost, when set, is asked as well: the hook for the same-team
	// Service exception when the list of Services is not static.
	AllowHost func(host string) bool
}

// HostAllowed reports whether host is on the allowlist.
func (p *Policy) HostAllowed(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	for _, a := range p.AllowHosts {
		a = normalizeHost(a)
		if suffix, ok := strings.CutPrefix(a, "*."); ok {
			if strings.HasSuffix(h, "."+suffix) {
				return true
			}
			continue
		}
		if a == h {
			return true
		}
	}
	return p.AllowHost != nil && p.AllowHost(h)
}

func normalizeHost(h string) string {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	h = strings.TrimPrefix(h, "[")
	return strings.TrimSuffix(h, "]")
}

// CheckIP returns nil when addr may be called by a host that is not on the
// allowlist, else the reason it may not.
func (p *Policy) CheckIP(addr netip.Addr) *DeniedError {
	return p.check(addr, false)
}

func (p *Policy) check(addr netip.Addr, allowed bool) *DeniedError {
	if !addr.IsValid() || addr.Zone() != "" {
		return &DeniedError{Addr: addr, Reason: ReasonInvalidHost}
	}
	ip := Unwrap(addr)
	deny := func(r Reason) *DeniedError { return &DeniedError{Addr: addr, Reason: r} }
	if isMetadata(ip) {
		return deny(ReasonMetadata)
	}
	if allowed {
		return nil
	}
	for _, c := range p.ClusterCIDRs {
		if c.Contains(ip) || c.Contains(addr) {
			return deny(ReasonCluster)
		}
	}
	for _, c := range p.DenyCIDRs {
		if c.Contains(ip) || c.Contains(addr) {
			return deny(ReasonDenied)
		}
	}
	if r := classify(ip); r != "" {
		return deny(r)
	}
	return nil
}

// Unwrap returns the IPv4 address carried inside an IPv4-mapped
// (::ffff:a.b.c.d), IPv4-compatible (::a.b.c.d), NAT64 (64:ff9b::/96) or
// 6to4 (2002::/16) IPv6 address, else addr itself.
func Unwrap(addr netip.Addr) netip.Addr {
	addr = addr.WithZone("")
	if addr.Is4() {
		return addr
	}
	if addr.Is4In6() {
		return addr.Unmap()
	}
	b := addr.As16()
	switch {
	case nat64.Contains(addr):
		return netip.AddrFrom4([4]byte(b[12:16]))
	case compat.Contains(addr) && addr != v6Unspecified && addr != v6Loopback:
		return netip.AddrFrom4([4]byte(b[12:16]))
	case sixToFour.Contains(addr):
		return netip.AddrFrom4([4]byte(b[2:6]))
	}
	return addr
}

var (
	compat    = netip.MustParsePrefix("::/96")
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
	global6   = netip.MustParsePrefix("2000::/3")

	v6Unspecified = netip.IPv6Unspecified()
	v6Loopback    = netip.IPv6Loopback()
)

var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("169.254.169.254"), // AWS, GCP, Azure, OpenStack, DigitalOcean
	netip.MustParseAddr("169.254.169.253"), // AWS DNS
	netip.MustParseAddr("169.254.170.2"),   // AWS ECS task metadata
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud
	netip.MustParseAddr("fd00:ec2::254"),   // AWS IPv6
}

func isMetadata(ip netip.Addr) bool {
	for _, m := range metadataAddrs {
		if ip == m {
			return true
		}
	}
	return false
}

type rangeRule struct {
	prefix netip.Prefix
	reason Reason
}

func rules(pairs ...string) []rangeRule {
	out := make([]rangeRule, 0, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, rangeRule{netip.MustParsePrefix(pairs[i]), Reason(pairs[i+1])})
	}
	return out
}

// The IANA special-purpose registries, most specific first.
var v4Rules = rules(
	"255.255.255.255/32", string(ReasonBroadcast),
	"0.0.0.0/8", string(ReasonUnspecified),
	"10.0.0.0/8", string(ReasonPrivate),
	"100.64.0.0/10", string(ReasonCGNAT),
	"127.0.0.0/8", string(ReasonLoopback),
	"169.254.0.0/16", string(ReasonLinkLocal),
	"172.16.0.0/12", string(ReasonPrivate),
	"192.0.0.0/24", string(ReasonReserved),
	"192.0.2.0/24", string(ReasonDocumentation),
	"192.88.99.0/24", string(ReasonReserved),
	"192.168.0.0/16", string(ReasonPrivate),
	"198.18.0.0/15", string(ReasonBenchmarking),
	"198.51.100.0/24", string(ReasonDocumentation),
	"203.0.113.0/24", string(ReasonDocumentation),
	"224.0.0.0/4", string(ReasonMulticast),
	"240.0.0.0/4", string(ReasonReserved),
)

var v6Rules = rules(
	"::/128", string(ReasonUnspecified),
	"::1/128", string(ReasonLoopback),
	"2001:db8::/32", string(ReasonDocumentation),
	"3fff::/20", string(ReasonDocumentation),
	"2001::/23", string(ReasonReserved),
	"fc00::/7", string(ReasonUniqueLocal),
	"fe80::/10", string(ReasonLinkLocal),
	"ff00::/8", string(ReasonMulticast),
)

func classify(ip netip.Addr) Reason {
	if ip.Is4() {
		for _, r := range v4Rules {
			if r.prefix.Contains(ip) {
				return r.reason
			}
		}
		return ""
	}
	for _, r := range v6Rules {
		if r.prefix.Contains(ip) {
			return r.reason
		}
	}
	if !global6.Contains(ip) {
		return ReasonReserved
	}
	return ""
}
