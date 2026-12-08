// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package egress is Ployd's outbound guard: the one place that decides
// whether Ployd may call a URL a user configured (edge rewrites, workflows,
// HTTP jobs, external database tests, webhooks).
//
// A [Guard] resolves the host itself, checks every address it got back
// against a [Policy], and connects only to an address it checked (pinning),
// so a DNS answer that changes between the check and the connection (DNS
// rebinding) cannot reach a private address. [NewHTTPClient] uses the guard
// for every connection, re-checks every redirect, and ignores proxy
// environment variables.
//
// Refused after resolution, and inside IPv4-mapped, IPv4-compatible, NAT64
// and 6to4 IPv6 addresses: loopback, private (RFC 1918), CGNAT, link-local,
// cloud metadata endpoints, unique-local, multicast, broadcast,
// documentation, benchmarking and other reserved ranges, plus the cluster's
// pod and service CIDRs given in the policy. A host on the policy's
// allowlist (an admin-named internal host, or a same-team project Service
// such as "web.ployd-t-acme.svc.cluster.local") skips the range checks, but
// a cloud metadata address is refused even then.
//
// The Rust crate crates/egress implements the same rules and runs the same
// table of cases (testdata/cases.json).
package egress
