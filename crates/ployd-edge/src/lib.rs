// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! ployd-edge serves SPA releases from object storage and wakes sleeping
//! previews. This is the WP-00 placeholder so the Rust toolchain builds and
//! tests in CI; WP-07 implements it.

/// The crate version, from Cargo.
pub const VERSION: &str = env!("CARGO_PKG_VERSION");

/// One line naming the binary and its version.
pub fn banner() -> String {
    format!("ployd-edge {VERSION}")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn banner_names_the_binary() {
        assert!(banner().starts_with("ployd-edge "));
    }
}
