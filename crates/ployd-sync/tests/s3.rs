// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! ployd-sync against real S3-compatible storage (SeaweedFS in CI).
//!
//! Skipped unless PLOYD_TEST_S3_ENDPOINT is set (e.g. http://127.0.0.1:8333).
//! The bucket (PLOYD_TEST_S3_BUCKET, default "ployd-sync-test") must exist.
//! Credentials: PLOYD_TEST_S3_ACCESS_KEY / PLOYD_TEST_S3_SECRET_KEY (default
//! "any"/"any", which SeaweedFS accepts when it has no identities set up).
//! The <1.5 s timing gate runs only with PLOYD_SYNC_TIMING=1 (nightly, fixed
//! runner); it is not part of the merge gate.

mod common;

use std::process::Command;
use std::time::{Instant, SystemTime, UNIX_EPOCH};

use common::{assert_valid_manifest, make_dist};
use object_store::ObjectStoreExt;
use ployd_sync::manifest::SyncConfig;
use ployd_sync::store::{S3Options, finish, s3_builder};
use ployd_sync::{SyncOptions, sync};

struct Env {
    endpoint: String,
    bucket: String,
    access: String,
    secret: String,
}

fn env() -> Option<Env> {
    let endpoint = std::env::var("PLOYD_TEST_S3_ENDPOINT")
        .ok()
        .filter(|s| !s.is_empty())?;
    let var = |k: &str, d: &str| std::env::var(k).unwrap_or_else(|_| d.to_owned());
    Some(Env {
        endpoint,
        bucket: var("PLOYD_TEST_S3_BUCKET", "ployd-sync-test"),
        access: var("PLOYD_TEST_S3_ACCESS_KEY", "any"),
        secret: var("PLOYD_TEST_S3_SECRET_KEY", "any"),
    })
}

/// 26 lowercase base-36 characters, unique per run.
fn release_id(n: u128) -> String {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos()
        * 10
        + n;
    let mut s = String::new();
    let mut v = nanos;
    for _ in 0..26 {
        s.insert(0, char::from_digit((v % 36) as u32, 36).unwrap());
        v /= 36;
    }
    format!("rel_{s}")
}

#[tokio::test(flavor = "multi_thread")]
async fn two_thousand_files_five_changed_then_none() {
    let Some(e) = env() else {
        eprintln!("PLOYD_TEST_S3_ENDPOINT not set; skipping");
        return;
    };
    // A fresh prefix per run, so earlier runs' blobs do not count.
    let prefix = format!("run-{}", release_id(0).trim_start_matches("rel_"));
    let opts = S3Options {
        bucket: e.bucket.clone(),
        endpoint: Some(e.endpoint.clone()),
        region: "us-east-1".into(),
        prefix: Some(prefix.clone()),
    };
    let store = finish(
        s3_builder(&opts)
            .with_access_key_id(&e.access)
            .with_secret_access_key(&e.secret),
        Some(&prefix),
    )
    .unwrap();
    let dist = tempfile::tempdir().unwrap();
    let paths = make_dist(dist.path(), 2000);
    let run = |rel: String| {
        let store = store.clone();
        let dir = dist.path().to_owned();
        async move {
            sync(
                store,
                SyncOptions {
                    dir,
                    release_id: rel,
                    config: SyncConfig::default(),
                    concurrency: 64,
                },
            )
            .await
            .unwrap()
        }
    };

    let (m1, s1) = run(release_id(1)).await;
    assert_eq!(s1.files, 2000);
    let all: u64 = m1
        .files
        .values()
        .map(|f| 1 + f.encodings.len() as u64)
        .sum();
    assert_eq!(s1.uploaded, all);
    eprintln!("first upload: {}", serde_json::to_string(&s1).unwrap());

    // Change 5 files: 3 JS, 1 PNG, 1 HTML.
    let changed: Vec<&String> = [1, 2, 3, 8, 9].iter().map(|&i| &paths[i]).collect();
    for (i, p) in changed.iter().enumerate() {
        let f = dist.path().join(p);
        let mut data = std::fs::read(&f).unwrap();
        data.extend_from_slice(format!("\n/* changed {i} */\n").as_bytes());
        std::fs::write(f, data).unwrap();
    }
    let rel2 = release_id(2);
    let started = Instant::now();
    let (m2, s2) = run(rel2.clone()).await;
    let took = started.elapsed();
    eprintln!(
        "5 changed of 2000: {} ({took:?})",
        serde_json::to_string(&s2).unwrap()
    );
    let expected: u64 = changed
        .iter()
        .map(|p| 1 + m2.files[&format!("/{p}")].encodings.len() as u64)
        .sum();
    assert_eq!(s2.uploaded, expected);
    assert!(expected > 5, "the changed text files have variants");
    if std::env::var("PLOYD_SYNC_TIMING").as_deref() == Ok("1") {
        assert!(took.as_secs_f64() < 1.5, "took {took:?}, budget 1.5 s");
    }

    let raw = store
        .get(&ployd_sync::manifest_path(&rel2))
        .await
        .unwrap()
        .bytes()
        .await
        .unwrap();
    assert_valid_manifest(&serde_json::from_slice(&raw).unwrap());
    let one = &m2.files[&format!("/{}", changed[0])];
    let blob = store
        .get(&ployd_sync::blob_path(&one.hash))
        .await
        .unwrap()
        .bytes()
        .await
        .unwrap();
    assert_eq!(blob, std::fs::read(dist.path().join(changed[0])).unwrap());

    // The CLI, unchanged files: zero uploads and a one-line JSON summary.
    let rel3 = release_id(3);
    let out = Command::new(env!("CARGO_BIN_EXE_ployd-sync"))
        .args(["--dir", dist.path().to_str().unwrap(), "--release", &rel3])
        .args([
            "--bucket",
            &e.bucket,
            "--endpoint",
            &e.endpoint,
            "--prefix",
            &prefix,
        ])
        .env("AWS_ACCESS_KEY_ID", &e.access)
        .env("AWS_SECRET_ACCESS_KEY", &e.secret)
        .output()
        .unwrap();
    assert!(
        out.status.success(),
        "{}",
        String::from_utf8_lossy(&out.stderr)
    );
    let stdout = String::from_utf8(out.stdout).unwrap();
    assert_eq!(stdout.lines().count(), 1, "{stdout}");
    let summary: serde_json::Value = serde_json::from_str(stdout.trim()).unwrap();
    eprintln!("CLI rerun: {}", stdout.trim());
    assert_eq!(summary["files"], 2000);
    assert_eq!(summary["uploaded"], 0);
    assert_eq!(summary["bytes"], 0);
    assert!(summary["ms"].is_u64());
    assert!(store.head(&ployd_sync::manifest_path(&rel3)).await.is_ok());

    // A failure exits non-zero: a bucket that does not exist.
    let out = Command::new(env!("CARGO_BIN_EXE_ployd-sync"))
        .args([
            "--dir",
            dist.path().to_str().unwrap(),
            "--release",
            &release_id(4),
        ])
        .args([
            "--bucket",
            "ployd-sync-no-such-bucket",
            "--endpoint",
            &e.endpoint,
        ])
        .env("AWS_ACCESS_KEY_ID", &e.access)
        .env("AWS_SECRET_ACCESS_KEY", &e.secret)
        .output()
        .unwrap();
    assert!(!out.status.success());
    assert!(out.stdout.is_empty());
}
