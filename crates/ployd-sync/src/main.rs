// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! `ployd-sync --dir dist --release <id> --bucket <bucket> [--endpoint URL]`

use std::path::PathBuf;
use std::process::ExitCode;

use anyhow::{Context, Result};
use clap::Parser;
use ployd_sync::manifest::SyncConfig;
use ployd_sync::store::{S3Options, s3_store};
use ployd_sync::{SyncOptions, sync};

/// Uploads an SPA build output to content-addressed storage and writes the
/// release manifest last. Prints a one-line JSON summary; exits non-zero on
/// any failure.
#[derive(Parser)]
#[command(name = "ployd-sync", version)]
struct Cli {
    /// Build output directory.
    #[arg(long, default_value = "dist")]
    dir: PathBuf,
    /// Release id (rel_ + 26 of [0-9a-z]); the manifest is manifests/<id>.json.
    #[arg(long)]
    release: String,
    /// Bucket name.
    #[arg(long, env = "PLOYD_SYNC_BUCKET")]
    bucket: String,
    /// S3-compatible endpoint (path-style), e.g. http://seaweedfs:8333.
    #[arg(long, env = "PLOYD_SYNC_ENDPOINT")]
    endpoint: Option<String>,
    #[arg(long, env = "AWS_REGION", default_value = "us-east-1")]
    region: String,
    /// Key prefix inside the bucket.
    #[arg(long)]
    prefix: Option<String>,
    /// JSON with routes, headers, redirects, fallback and publicEnv (written by
    /// the builder from ployd.toml). Every key is optional.
    #[arg(long)]
    config: Option<PathBuf>,
    /// Blobs checked or uploaded at once.
    #[arg(long, default_value_t = 64)]
    concurrency: usize,
}

fn main() -> ExitCode {
    let cli = Cli::parse();
    let rt = match tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(e) => {
            eprintln!("ployd-sync: starting runtime: {e}");
            return ExitCode::FAILURE;
        }
    };
    match rt.block_on(run(cli)) {
        Ok(line) => {
            println!("{line}");
            ExitCode::SUCCESS
        }
        Err(e) => {
            eprintln!("ployd-sync: {e:#}");
            ExitCode::FAILURE
        }
    }
}

async fn run(cli: Cli) -> Result<String> {
    let config = match &cli.config {
        Some(p) => {
            let raw = std::fs::read(p).with_context(|| format!("reading {}", p.display()))?;
            serde_json::from_slice::<SyncConfig>(&raw)
                .with_context(|| format!("parsing {}", p.display()))?
        }
        None => SyncConfig::default(),
    };
    let store = s3_store(&S3Options {
        bucket: cli.bucket,
        endpoint: cli.endpoint,
        region: cli.region,
        prefix: cli.prefix,
    })?;
    let (_, summary) = sync(
        store,
        SyncOptions {
            dir: cli.dir,
            release_id: cli.release,
            config,
            concurrency: cli.concurrency,
        },
    )
    .await?;
    Ok(serde_json::to_string(&summary)?)
}
