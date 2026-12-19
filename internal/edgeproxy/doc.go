// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package edgeproxy is ployd-edge: it serves every SPA environment from one
// shared service (WP-07). Hostname -> release manifest (kept current over
// the edge control stream, with a last-known-good copy on disk and
// routes/current.json in object storage), content-addressed blobs from
// object storage with an in-memory LRU and a disk cache, and the manifest's
// routing rules (redirects, rewrites, headers, SPA fallback). It is also the
// front door and wake proxy of server-app previews (WP-14): it holds the
// first requests to a sleeping preview while ployd-api wakes it.
//
// The file names follow the Rust crate it replaces (crates/ployd-edge):
// manifest, routes, content, lru, serve, access, proxy, upstream, wake,
// traffic, geo, control, gc, metrics and app.
package edgeproxy
