// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! ployd-edge serves every SPA environment from one shared service (WP-07):
//! hostname → release manifest (kept current over the edge control stream,
//! with a last-known-good copy on disk and `routes/current.json` in object
//! storage), content-addressed blobs from object storage with an in-memory
//! LRU and a disk cache, and the manifest's routing rules. It is also the
//! front door and wake proxy of server-app previews (WP-14): it holds the
//! first requests to a sleeping preview while ployd-api wakes it.

pub mod access;
pub mod app;
pub mod content;
pub mod control;
pub mod gc;
pub mod geo;
pub mod lru;
pub mod manifest;
pub mod metrics;
pub mod proxy;
pub mod routes;
pub mod serve;
pub mod traffic;
pub mod upstream;
pub mod wake;

/// The crate version, from Cargo.
pub const VERSION: &str = env!("CARGO_PKG_VERSION");

/// One line naming the binary and its version.
pub fn banner() -> String {
    format!("ployd-edge {VERSION}")
}

/// Logs one line to stderr.
pub fn log(msg: &str) {
    eprintln!("ployd-edge: {msg}");
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn banner_names_the_binary() {
        assert!(banner().starts_with("ployd-edge "));
    }
}
