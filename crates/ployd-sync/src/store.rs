// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The S3-compatible store (AWS, SeaweedFS, MinIO) the CLI writes to.

use std::sync::Arc;

use anyhow::{Context, Result};
use object_store::aws::AmazonS3Builder;
use object_store::prefix::PrefixStore;
use object_store::{ClientOptions, ObjectStore};

pub struct S3Options {
    pub bucket: String,
    /// Custom endpoint, e.g. `http://seaweedfs:8333`. Requests are path-style.
    pub endpoint: Option<String>,
    pub region: String,
    /// Optional key prefix inside the bucket.
    pub prefix: Option<String>,
}

/// Builds the store. Credentials come from the usual `AWS_*` variables
/// (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, ...).
pub fn s3_store(opts: &S3Options) -> Result<Arc<dyn ObjectStore>> {
    finish(s3_builder(opts), opts.prefix.as_deref())
}

/// The configured builder, for callers that add credentials of their own.
pub fn s3_builder(opts: &S3Options) -> AmazonS3Builder {
    let mut b = AmazonS3Builder::from_env()
        .with_bucket_name(&opts.bucket)
        .with_region(&opts.region)
        .with_virtual_hosted_style_request(false)
        // Payloads are content-addressed and checked by hash; skipping the
        // SHA-256 payload signature saves hashing every byte twice.
        .with_unsigned_payload(true)
        .with_client_options(ClientOptions::new().with_pool_max_idle_per_host(256));
    if let Some(ep) = &opts.endpoint {
        b = b
            .with_endpoint(ep)
            .with_allow_http(ep.starts_with("http://"));
    }
    b
}

/// Builds the client and applies the key prefix, if any.
pub fn finish(b: AmazonS3Builder, prefix: Option<&str>) -> Result<Arc<dyn ObjectStore>> {
    let s3 = b.build().context("configuring S3 client")?;
    Ok(match prefix.map(|p| p.trim_matches('/')) {
        Some(p) if !p.is_empty() => Arc::new(PrefixStore::new(s3, p)),
        _ => Arc::new(s3),
    })
}
