// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! ployd-sync against object_store's InMemory store.

mod common;

use std::io::Read;
use std::sync::Arc;

use common::{Recording, assert_valid_manifest, make_dist, noise, text};
use object_store::memory::InMemory;
use object_store::{ObjectStore, ObjectStoreExt};
use ployd_sync::manifest::{Manifest, SyncConfig};
use ployd_sync::{Summary, SyncOptions, blob_path, manifest_path, sync};

const REL_A: &str = "rel_00000000000000000000000001";
const REL_B: &str = "rel_00000000000000000000000002";

fn opts(dir: &std::path::Path, release: &str, config: SyncConfig) -> SyncOptions {
    SyncOptions {
        dir: dir.to_owned(),
        release_id: release.to_owned(),
        config,
        concurrency: 64,
    }
}

async fn get(store: &dyn ObjectStore, key: &str) -> Vec<u8> {
    store
        .get(&key.into())
        .await
        .unwrap()
        .bytes()
        .await
        .unwrap()
        .to_vec()
}

async fn run(store: Arc<dyn ObjectStore>, dir: &std::path::Path, rel: &str) -> (Manifest, Summary) {
    sync(store, opts(dir, rel, SyncConfig::default()))
        .await
        .unwrap()
}

#[tokio::test]
async fn manifest_validates_and_blobs_hold_the_bytes() {
    let dir = tempfile::tempdir().unwrap();
    let d = dir.path();
    std::fs::create_dir_all(d.join("assets")).unwrap();
    let js = text(1, 5000);
    std::fs::write(d.join("index.html"), text(2, 700)).unwrap();
    std::fs::write(d.join("assets/app.js"), &js).unwrap();
    std::fs::write(d.join("assets/logo.png"), noise(3, 900)).unwrap();
    std::fs::write(d.join("tiny.css"), b"a{}").unwrap();
    let config: SyncConfig = serde_json::from_str(
        r#"{
          "routes": [{"source": "/api/*", "destination": "https://api.example.com/:splat"}],
          "headers": [{"source": "/assets/*", "headers": {"Cache-Control": "public, max-age=31536000, immutable"}}],
          "redirects": [{"source": "/old", "destination": "/new", "status": 308}],
          "publicEnv": {"PUBLIC_API": "https://api.example.com"}
        }"#,
    )
    .unwrap();
    let store: Arc<dyn ObjectStore> = Arc::new(InMemory::new());
    let (m, summary) = sync(store.clone(), opts(d, REL_A, config)).await.unwrap();

    let stored: serde_json::Value =
        serde_json::from_slice(&get(&*store, &format!("manifests/{REL_A}.json")).await).unwrap();
    assert_valid_manifest(&stored);
    assert_eq!(serde_json::to_value(&m).unwrap(), stored);
    assert_eq!(m.fallback.as_deref(), Some("/index.html"));
    assert_eq!(m.routes.len(), 1);
    assert_eq!(
        m.public_env.as_ref().unwrap()["PUBLIC_API"],
        "https://api.example.com"
    );

    let app = &m.files["/assets/app.js"];
    assert_eq!(app.content_type, "text/javascript; charset=utf-8");
    assert_eq!(app.size, js.len() as u64);
    assert_eq!(get(&*store, &format!("blobs/{}", app.hash)).await, js);
    let names: Vec<_> = app.encodings.iter().map(|e| e.encoding.as_str()).collect();
    assert_eq!(names, ["br", "gzip"]);
    for e in &app.encodings {
        let raw = get(&*store, &format!("blobs/{}", e.hash)).await;
        assert_eq!(raw.len() as u64, e.size);
        assert_eq!(blake3::hash(&raw).to_hex().as_str(), e.hash);
        let mut back = Vec::new();
        match e.encoding.as_str() {
            "br" => brotli::Decompressor::new(&raw[..], 4096)
                .read_to_end(&mut back)
                .unwrap(),
            _ => flate2::read::GzDecoder::new(&raw[..])
                .read_to_end(&mut back)
                .unwrap(),
        };
        assert_eq!(back, js);
    }
    // Binary and tiny files get no variants.
    assert!(m.files["/assets/logo.png"].encodings.is_empty());
    assert!(m.files["/tiny.css"].encodings.is_empty());

    let variants: u64 = m.files.values().map(|f| f.encodings.len() as u64).sum();
    assert_eq!(summary.files, 4);
    assert_eq!(summary.uploaded, 4 + variants);
    assert_eq!(summary.skipped, 0);
}

#[tokio::test]
async fn rerun_with_no_changes_uploads_zero_blobs() {
    let dir = tempfile::tempdir().unwrap();
    make_dist(dir.path(), 300);
    let store = Recording::new(Arc::new(InMemory::new()));
    let (m1, s1) = run(store.clone(), dir.path(), REL_A).await;
    assert!(s1.uploaded >= 300);
    store.take_writes();

    let (m2, s2) = run(store.clone(), dir.path(), REL_B).await;
    assert_eq!(s2.uploaded, 0, "{s2:?}");
    assert_eq!(s2.bytes, 0);
    assert_eq!(s2.skipped, s1.uploaded);
    // The only write is the new manifest.
    assert_eq!(store.take_writes(), [format!("manifests/{REL_B}.json")]);
    assert_eq!(m1.files, m2.files);
}

#[tokio::test]
async fn only_changed_files_and_their_variants_upload() {
    let dir = tempfile::tempdir().unwrap();
    let paths = make_dist(dir.path(), 300);
    let store = Recording::new(Arc::new(InMemory::new()));
    run(store.clone(), dir.path(), REL_A).await;

    let changed = [&paths[1], &paths[7], &paths[8], &paths[9], &paths[0]];
    for (i, p) in changed.iter().enumerate() {
        let f = dir.path().join(p);
        let mut data = std::fs::read(&f).unwrap();
        data.extend_from_slice(format!("\n/* change {i} */\n").as_bytes());
        std::fs::write(f, data).unwrap();
    }
    store.take_writes();
    let (m, s) = run(store.clone(), dir.path(), REL_B).await;
    let expected: u64 = changed
        .iter()
        .map(|p| 1 + m.files[&format!("/{p}")].encodings.len() as u64)
        .sum();
    assert_eq!(s.uploaded, expected, "{s:?}");
    let blob_writes = store
        .take_writes()
        .into_iter()
        .filter(|w| w.starts_with("blobs/"))
        .count();
    assert_eq!(blob_writes as u64, expected);
}

#[tokio::test]
async fn manifest_is_written_last() {
    let dir = tempfile::tempdir().unwrap();
    make_dist(dir.path(), 50);
    let store = Recording::new(Arc::new(InMemory::new()));
    run(store.clone(), dir.path(), REL_A).await;
    let writes = store.take_writes();
    assert_eq!(writes.last().unwrap(), &format!("manifests/{REL_A}.json"));
    assert_eq!(
        writes
            .iter()
            .filter(|w| w.starts_with("manifests/"))
            .count(),
        1
    );
}

#[tokio::test]
async fn a_failed_blob_fails_the_sync_and_writes_no_manifest() {
    let dir = tempfile::tempdir().unwrap();
    std::fs::write(dir.path().join("index.html"), text(9, 900)).unwrap();
    std::fs::write(dir.path().join("a.png"), noise(9, 900)).unwrap();
    let inner: Arc<dyn ObjectStore> = Arc::new(InMemory::new());
    let store = Recording::new(inner.clone());
    let png_hash = blake3::hash(&noise(9, 900)).to_hex().to_string();
    *store.fail_on.lock().unwrap() = Some(png_hash);
    let err = sync(
        store.clone(),
        opts(dir.path(), REL_A, SyncConfig::default()),
    )
    .await
    .unwrap_err();
    assert!(format!("{err:#}").contains("a.png"), "{err:#}");
    assert!(inner.head(&manifest_path(REL_A)).await.is_err());
}

#[tokio::test]
async fn identical_files_share_one_blob() {
    let dir = tempfile::tempdir().unwrap();
    std::fs::write(dir.path().join("a.js"), text(5, 3000)).unwrap();
    std::fs::write(dir.path().join("b.js"), text(5, 3000)).unwrap();
    let store: Arc<dyn ObjectStore> = Arc::new(InMemory::new());
    let (m, s) = run(store, dir.path(), REL_A).await;
    assert_eq!(m.files["/a.js"], m.files["/b.js"]);
    assert_eq!(s.uploaded, 1 + m.files["/a.js"].encodings.len() as u64);
    assert_eq!(m.fallback, None, "no index.html, so no default fallback");
}

#[tokio::test]
async fn large_files_use_multipart() {
    let dir = tempfile::tempdir().unwrap();
    let big = noise(
        11,
        (ployd_sync::MULTIPART_THRESHOLD + 3 * 1024 * 1024) as usize,
    );
    std::fs::write(dir.path().join("big.bin"), &big).unwrap();
    let store = Recording::new(Arc::new(InMemory::new()));
    let (m, s) = run(store.clone(), dir.path(), REL_A).await;
    let hash = &m.files["/big.bin"].hash;
    assert_eq!(
        *store.multipart.lock().unwrap(),
        [blob_path(hash).to_string()]
    );
    assert_eq!(get(&*store, &format!("blobs/{hash}")).await, big);
    assert_eq!(s.bytes, big.len() as u64);
}

#[tokio::test]
async fn bad_inputs_fail_before_uploading() {
    let dir = tempfile::tempdir().unwrap();
    std::fs::write(dir.path().join("index.html"), b"x").unwrap();
    let store = Recording::new(Arc::new(InMemory::new()));
    assert!(
        sync(
            store.clone(),
            opts(dir.path(), "rel_BAD", SyncConfig::default())
        )
        .await
        .is_err()
    );
    let cfg: SyncConfig = serde_json::from_str(r#"{"fallback":"/missing.html"}"#).unwrap();
    assert!(
        sync(store.clone(), opts(dir.path(), REL_A, cfg))
            .await
            .is_err()
    );
    let missing = dir.path().join("nope");
    assert!(
        sync(store.clone(), opts(&missing, REL_A, SyncConfig::default()))
            .await
            .is_err()
    );
    assert!(store.take_writes().is_empty());
}
