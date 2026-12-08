// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! `ployd-edge gc`: mark-and-sweep with a 24 h grace period.

mod common;

use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use common::*;
use object_store::path::Path as ObjPath;
use object_store::{ObjectStore, ObjectStoreExt};
use ployd_edge::gc::{self, GcOptions};
use serde_json::json;

const H: i64 = 3600;

fn now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_secs() as i64
}

fn at(t: i64) -> GcOptions {
    GcOptions {
        now: t,
        holder: "test".into(),
        ..Default::default()
    }
}

async fn exists(store: &Arc<dyn ObjectStore>, key: &str) -> bool {
    store.head(&ObjPath::from(key)).await.is_ok()
}

#[tokio::test]
async fn sweeps_only_after_two_runs_a_grace_period_apart() {
    let store = store();
    let _ = release(
        &store,
        &rel("live"),
        &files(&[("/index.html", "live"), ("/assets/a.js", "a")]),
        &BTreeMap::new(),
        json!({}),
    )
    .await;
    let live = blake3::hash(b"live").to_hex().to_string();
    let orphan = put_blob(&store, b"orphan").await;
    let later = put_blob(&store, b"referenced later").await;
    put(&store, &format!("encodings/{orphan}.json"), "[]").await;
    // Pretend the blobs are two days old.
    let t0 = now() + 48 * H;

    let r = gc::run(store.clone(), at(t0)).await.unwrap();
    assert_eq!(r.manifests, 1);
    assert_eq!(r.blobs, 4);
    assert_eq!(r.new_candidates, 2);
    assert!(r.deleted.is_empty(), "first sighting never deletes");

    // A deploy that skipped the existing blob writes its manifest now.
    let mut f = BTreeMap::new();
    f.insert("/x.js".to_owned(), "referenced later".to_owned());
    release(
        &store,
        &rel("new"),
        &f,
        &BTreeMap::new(),
        json!({"fallback": null}),
    )
    .await;

    let r = gc::run(store.clone(), at(t0 + H)).await.unwrap();
    assert!(r.deleted.is_empty(), "still inside the grace period");

    let r = gc::run(store.clone(), at(t0 + 25 * H)).await.unwrap();
    assert_eq!(r.deleted, vec![orphan.clone()]);
    assert!(!exists(&store, &format!("blobs/{orphan}")).await);
    assert!(!exists(&store, &format!("encodings/{orphan}.json")).await);
    assert!(exists(&store, &format!("blobs/{live}")).await);
    assert!(exists(&store, &format!("blobs/{later}")).await);
    assert!(!exists(&store, gc::LOCK_KEY).await, "the lock is released");
}

#[tokio::test]
async fn a_freshly_uploaded_blob_is_never_swept() {
    let store = store();
    let young = put_blob(&store, b"just uploaded").await;
    // gc saw this hash unreferenced long ago (an earlier, deleted upload).
    put(
        &store,
        gc::STATE_KEY,
        serde_json::to_vec(&json!({"candidates": {young.clone(): now() - 72 * H}})).unwrap(),
    )
    .await;
    let r = gc::run(store.clone(), at(now())).await.unwrap();
    assert!(r.deleted.is_empty());
    assert!(exists(&store, &format!("blobs/{young}")).await);
}

#[tokio::test]
async fn an_unreadable_manifest_stops_the_sweep() {
    let store = store();
    let orphan = put_blob(&store, b"orphan").await;
    put(
        &store,
        gc::STATE_KEY,
        serde_json::to_vec(&json!({"candidates": {orphan.clone(): 0}})).unwrap(),
    )
    .await;
    put(&store, "manifests/rel_broken.json", "{not json").await;
    assert!(gc::run(store.clone(), at(now() + 48 * H)).await.is_err());
    assert!(exists(&store, &format!("blobs/{orphan}")).await);
}

#[tokio::test]
async fn single_writer_lock_and_dry_run() {
    let store = store();
    let orphan = put_blob(&store, b"orphan").await;
    put(
        &store,
        gc::STATE_KEY,
        serde_json::to_vec(&json!({"candidates": {orphan.clone(): 0}})).unwrap(),
    )
    .await;
    let t = now() + 48 * H;
    put(
        &store,
        gc::LOCK_KEY,
        serde_json::to_vec(&json!({"holder": "other", "expires": t + H})).unwrap(),
    )
    .await;
    let err = gc::run(store.clone(), at(t)).await.unwrap_err();
    assert!(err.to_string().contains("another gc"), "{err}");

    // A dry run reports without the lock and deletes nothing.
    let mut o = at(t);
    o.dry_run = true;
    let r = gc::run(store.clone(), o).await.unwrap();
    assert_eq!(r.deleted, vec![orphan.clone()]);
    assert!(exists(&store, &format!("blobs/{orphan}")).await);

    // An expired lock is taken over.
    let r = gc::run(store.clone(), at(t + 2 * H)).await.unwrap();
    assert_eq!(r.deleted, vec![orphan.clone()]);
    assert!(!exists(&store, &format!("blobs/{orphan}")).await);
}
