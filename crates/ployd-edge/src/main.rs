// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! `ployd-edge` (or `ployd-edge serve`) runs the edge; `ployd-edge gc`
//! sweeps unreferenced blobs (run it from a single CronJob only).

use std::process::ExitCode;
use std::time::Duration;

use ployd_edge::app::Config;
use ployd_edge::gc::{self, GcOptions};

const USAGE: &str = "usage: ployd-edge [serve]
       ployd-edge gc [--dry-run] [--grace-hours N]
       ployd-edge --version

Configuration is read from the environment: PLOYD_EDGE_ADDR, PLOYD_EDGE_METRICS_ADDR,
PLOYD_API_GRPC, PLOYD_EDGE_TOKEN, PLOYD_EDGE_STATE_DIR, PLOYD_S3_ENDPOINT, PLOYD_S3_BUCKET,
PLOYD_S3_REGION, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, PLOYD_EDGE_MEMORY_CACHE_MB,
PLOYD_EDGE_DISK_CACHE_MB, PLOYD_EDGE_CLUSTER_CIDRS, PLOYD_EDGE_EGRESS_ALLOW_HOSTS,
PLOYD_EDGE_GEOIP_DB, PLOYD_EDGE_WAKE_QUEUE.";

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let rt = match tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(e) => {
            eprintln!("ployd-edge: {e}");
            return ExitCode::FAILURE;
        }
    };
    let res = match args.first().map(String::as_str) {
        None | Some("serve") => rt.block_on(async {
            let cfg = Config::from_env()?;
            ployd_edge::app::run(cfg).await
        }),
        Some("gc") => rt.block_on(run_gc(&args[1..])),
        Some("--version" | "version") => {
            println!("{}", ployd_edge::banner());
            Ok(())
        }
        Some("-h" | "--help" | "help") => {
            println!("{USAGE}");
            Ok(())
        }
        Some(other) => Err(anyhow::anyhow!("unknown command {other:?}\n{USAGE}")),
    };
    match res {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("ployd-edge: {e:#}");
            ExitCode::FAILURE
        }
    }
}

async fn run_gc(args: &[String]) -> anyhow::Result<()> {
    let mut opts = GcOptions::default();
    let mut it = args.iter();
    while let Some(a) = it.next() {
        match a.as_str() {
            "--dry-run" => opts.dry_run = true,
            "--grace-hours" => {
                let h: u64 = it
                    .next()
                    .ok_or_else(|| anyhow::anyhow!("--grace-hours needs a value"))?
                    .parse()?;
                opts.grace = Duration::from_secs(h * 3600);
            }
            other => anyhow::bail!("unknown gc flag {other:?}\n{USAGE}"),
        }
    }
    let store = Config::from_env()?.store()?;
    let report = gc::run(store, opts).await?;
    println!("{}", serde_json::to_string(&report)?);
    Ok(())
}
