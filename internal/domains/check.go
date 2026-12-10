// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package domains

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
)

// Resolver is the part of *net.Resolver the check uses.
type Resolver interface {
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// NewResolver returns a resolver asking nameserver (host:port) for every
// query, or the system's resolver when nameserver is empty. Tests and the
// kind e2e point it at a fake DNS server.
func NewResolver(nameserver string) *net.Resolver {
	if nameserver == "" {
		return net.DefaultResolver
	}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 5 * time.Second}
		return d.DialContext(ctx, network, nameserver)
	}}
}

// Result is one check's outcome.
type Result struct {
	// Verification is PendingDNS, PendingOwnership or Verified.
	Verification string
	// Message says what is missing (empty when verified).
	Message string
	// Temporary means the resolver could not answer (timeout, SERVFAIL):
	// nothing was learnt and the domain keeps its state.
	Temporary bool
}

// Check looks host up and reports whether it points at target and holds
// token in its TXT challenge record.
func Check(ctx context.Context, r Resolver, target Target, host, token string) Result {
	ok, msg, temp := pointsAt(ctx, r, target, host)
	switch {
	case temp:
		return Result{Temporary: true, Message: msg}
	case !ok:
		return Result{Verification: PendingDNS, Message: msg}
	}
	name := ChallengeName(host)
	txts, err := r.LookupTXT(ctx, fqdn(name))
	if err != nil {
		if temporary(err) {
			return Result{Temporary: true, Message: "looking up TXT " + name + ": " + err.Error()}
		}
		return Result{Verification: PendingOwnership, Message: "no TXT record " + name}
	}
	for _, t := range txts {
		if strings.TrimSpace(t) == token {
			return Result{Verification: Verified}
		}
	}
	return Result{Verification: PendingOwnership, Message: "TXT record " + name + " does not hold this project's token"}
}

// pointsAt: a CNAME (chain) ending at target.CNAME, or any address of
// host among the gateway's (target.Addresses plus what target.CNAME
// resolves to).
func pointsAt(ctx context.Context, r Resolver, target Target, host string) (ok bool, msg string, temp bool) {
	cname, err := r.LookupCNAME(ctx, fqdn(host))
	if err != nil {
		if temporary(err) {
			return false, "looking up " + host + ": " + err.Error(), true
		}
		return false, host + " does not resolve", false
	}
	if target.CNAME != "" && Normalize(cname) == target.CNAME {
		return true, "", false
	}
	addrs, err := r.LookupHost(ctx, fqdn(host))
	if err != nil {
		if temporary(err) {
			return false, "looking up " + host + ": " + err.Error(), true
		}
		addrs = nil
	}
	gw := slices.Clone(target.Addresses)
	if target.CNAME != "" {
		if a, err := r.LookupHost(ctx, fqdn(target.CNAME)); err == nil {
			gw = append(gw, a...)
		}
	}
	for _, a := range addrs {
		if slices.Contains(gw, a) {
			return true, "", false
		}
	}
	want := "a CNAME to " + target.CNAME
	if target.CNAME == "" {
		want = "an address record"
	}
	if len(target.Addresses) > 0 {
		want += " or an A record to " + strings.Join(target.Addresses, ", ")
	}
	return false, fmt.Sprintf("%s does not point at the gateway: create %s", host, want), false
}

// fqdn makes name absolute, so no search domain is tried.
func fqdn(name string) string { return strings.TrimSuffix(name, ".") + "." }

// temporary: anything but a clear "no such name / no such record".
func temporary(err error) bool {
	var de *net.DNSError
	if errors.As(err, &de) {
		return !de.IsNotFound
	}
	return true
}
