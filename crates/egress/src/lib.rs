// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Ployd's outbound guard: the one place that decides whether Ployd may call
//! a URL a user configured (edge rewrites, workflows, HTTP jobs, external
//! database tests, webhooks). It is the Rust twin of `internal/egress` and
//! runs the same table of cases (`internal/egress/testdata/cases.json`).
//!
//! A [`Guard`] resolves the host itself, checks every address it got back
//! against a [`Policy`], and connects only to an address it checked, so a
//! DNS answer that changes between the check and the connection (DNS
//! rebinding) cannot reach a private address. [`GuardedConnector`] is a
//! hyper-util connector built on it; every connection, including each one a
//! redirect leads to, goes through the check. Code that follows redirects
//! also calls [`Guard::check_redirect`] for each hop.
//!
//! Refused after resolution, and inside IPv4-mapped, IPv4-compatible, NAT64
//! and 6to4 IPv6 addresses: loopback, private, CGNAT, link-local, cloud
//! metadata, unique-local, multicast, broadcast, documentation,
//! benchmarking and other reserved ranges, plus the cluster's pod and
//! service CIDRs. A host on the allowlist (an admin-named internal host or a
//! same-team project Service) skips the range checks, but never reaches a
//! cloud metadata address.

mod connector;
mod guard;
mod host;
mod policy;

pub use connector::GuardedConnector;
pub use guard::{DEFAULT_MAX_REDIRECTS, Error, Guard, Resolver, SystemResolver};
pub use host::parse_host;
pub use policy::{Cidr, Denied, Policy, Reason, unwrap};
