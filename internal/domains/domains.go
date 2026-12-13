// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package domains holds the custom-domain rules of ployd-api (WP-17): which
// hostnames a project may claim, the per-project ownership token, and the
// DNS check that moves a domain from pending to verified.
//
// A domain is attached only after two DNS facts check out: the hostname
// points at the gateway (a CNAME to the gateway hostname, or an A/AAAA
// record to one of its addresses) and TXT _ployd-challenge.<hostname>
// holds the project's token. The Checker runs the check every minute for
// every domain (and on POST /domains/{id}/verify) and writes the result to
// Postgres with an outbox row; ployd-operator then asks cert-manager for a
// certificate and, once it is ready, attaches the hostname through a
// ListenerSet and the production HTTPRoute (internal/operator/domain.go).
package domains

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ReservedLabels can never be claimed under the main domain (main.md,
// "Hostnames").
var ReservedLabels = []string{"hooks", "registry", "api", "admin", "www"}

// MaxPerEnvironment bounds an environment's custom domains: its one
// HTTPRoute holds at most 16 hostnames (Gateway API), one of which is the
// environment's own. An install's total is not bounded by the Gateway:
// each domain brings its own ListenerSet.
const MaxPerEnvironment = 15

// ChallengePrefix is the label of the ownership TXT record.
const ChallengePrefix = "_ployd-challenge"

// Errors of Validate.
var (
	ErrInvalid  = errors.New("invalid hostname")
	ErrReserved = errors.New("reserved hostname")
)

// hostnameRE is openapi.yaml's Hostname: two labels at least, letters in
// the last.
var hostnameRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// Normalize lowercases host and drops a trailing dot.
func Normalize(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// Validate reports whether host (normalised) may be claimed as a custom
// domain on an install with these main and preview domains: a valid DNS
// name, not the main or preview domain nor anything under them (those
// names are Ployd's own: project, preview and reserved hostnames such as
// api.<main-domain>).
func Validate(host, mainDomain, previewDomain string) error {
	if len(host) > 253 || !hostnameRE.MatchString(host) {
		return fmt.Errorf("%w: %q is not a DNS name of at least two labels", ErrInvalid, host)
	}
	for _, d := range []string{Normalize(mainDomain), Normalize(previewDomain)} {
		if d == "" {
			continue
		}
		label, under := strings.CutSuffix(host, "."+d)
		switch {
		case host == d:
			return fmt.Errorf("%w: %s is this install's own domain", ErrReserved, host)
		case under && slices.Contains(ReservedLabels, label):
			return fmt.Errorf("%w: %s is a reserved name", ErrReserved, host)
		case under:
			return fmt.Errorf("%w: names under %s belong to Ployd's projects and previews", ErrReserved, d)
		}
	}
	return nil
}

// ChallengeName is the TXT record that proves ownership of host.
func ChallengeName(host string) string { return ChallengePrefix + "." + host }

// NewToken returns a fresh ownership token.
func NewToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "ployd-" + hex.EncodeToString(b)
}

// Verification states (domains.verification_state).
const (
	PendingDNS       = "pending_dns"
	PendingOwnership = "pending_ownership"
	Verified         = "verified"
	Failed           = "error"
)

// State is the API's Domain.state for a row: pending_dns and
// pending_ownership until the check passes, then pending_certificate until
// ployd-operator reports the certificate issued and the listener attached
// (active); error when a verified domain stopped checking out.
func State(verification, tls string) string {
	switch {
	case verification == Failed || tls == "error":
		return "error"
	case verification == Verified && tls == "issued":
		return "active"
	case verification == Verified:
		return "pending_certificate"
	case verification == PendingOwnership:
		return PendingOwnership
	}
	return PendingDNS
}

// Target is where a custom domain must point: a CNAME to CNAME, or an
// address record to one of Addresses.
type Target struct {
	CNAME     string
	Addresses []string
}

// TargetConfig is the install's configuration of Target (chart values
// domains.target and domains.addresses).
type TargetConfig struct {
	// CNAME defaults to cname.<main-domain>, which the main domain's
	// wildcard record already sends to the gateway.
	CNAME     string
	Addresses []string
}

// For returns the target on an install with mainDomain.
func (c TargetConfig) For(mainDomain string) Target {
	t := Target{CNAME: Normalize(c.CNAME), Addresses: slices.Clone(c.Addresses)}
	if t.CNAME == "" && mainDomain != "" {
		t.CNAME = "cname." + Normalize(mainDomain)
	}
	return t
}
