// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! `ployd-edge gc`: mark-and-sweep of `blobs/` with a grace period.
//!
//! Mark: every blob named by any manifest under `manifests/` (a manifest
//! that cannot be read stops the run: sweeping without it could delete live
//! blobs). Sweep: a blob nobody names is deleted only when it has been
//! unreferenced on two runs at least `grace` (default 24 h) apart AND its
//! object is older than `grace`. The first sighting is kept in
//! `gc/state.json`. This is what makes the race safe: ployd-sync skips a blob
//! that already exists and writes its manifest minutes later; a blob it
//! relied on is either already marked or still a candidate younger than the
//! grace period when the manifest lands, and the next run marks it.
//!
//! Single writer. Run it as ONE CronJob (`concurrencyPolicy: Forbid`), never
//! from the serving replicas. As a second line, the run takes `gc/lock`
//! with a create-only PUT (`If-None-Match: *`) and refuses to start while
//! another unexpired lock exists; on a store that does not support
//! conditional PUTs it warns and relies on the CronJob alone.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use anyhow::{Context, Result, bail};
use futures::TryStreamExt;
use object_store::path::Path as ObjPath;
use object_store::{ObjectStore, ObjectStoreExt, PutMode, PutOptions, PutPayload};
use serde::{Deserialize, Serialize};

use crate::content::valid_hash;
use crate::manifest::Manifest;

pub const STATE_KEY: &str = "gc/state.json";
pub const LOCK_KEY: &str = "gc/lock";
pub const DEFAULT_GRACE: Duration = Duration::from_secs(24 * 3600);
const LOCK_TTL_SECS: i64 = 3600;

pub struct GcOptions {
    pub grace: Duration,
    pub dry_run: bool,
    /// Unix seconds; the clock, injectable for tests.
    pub now: i64,
    pub holder: String,
}

impl Default for GcOptions {
    fn default() -> Self {
        GcOptions {
            grace: DEFAULT_GRACE,
            dry_run: false,
            now: SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .map_or(0, |d| d.as_secs() as i64),
            holder: std::env::var("HOSTNAME").unwrap_or_else(|_| "ployd-edge-gc".into()),
        }
    }
}

#[derive(Debug, Default, Serialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct GcReport {
    pub manifests: usize,
    pub marked: usize,
    pub blobs: usize,
    pub new_candidates: usize,
    pub deleted: Vec<String>,
    pub dry_run: bool,
}

#[derive(Debug, Default, Serialize, Deserialize)]
struct State {
    /// Blob hash → unix seconds it was first seen unreferenced.
    candidates: HashMap<String, i64>,
}

#[derive(Serialize, Deserialize)]
struct Lock {
    holder: String,
    expires: i64,
}

async fn get_opt(store: &dyn ObjectStore, key: &str) -> Result<Option<bytes::Bytes>> {
    match store.get(&ObjPath::from(key)).await {
        Ok(g) => Ok(Some(g.bytes().await?)),
        Err(object_store::Error::NotFound { .. }) => Ok(None),
        Err(e) => Err(e.into()),
    }
}

async fn lock(store: &dyn ObjectStore, opts: &GcOptions) -> Result<bool> {
    let body = serde_json::to_vec(&Lock {
        holder: opts.holder.clone(),
        expires: opts.now + LOCK_TTL_SECS,
    })?;
    let create = PutOptions {
        mode: PutMode::Create,
        ..Default::default()
    };
    match store
        .put_opts(
            &ObjPath::from(LOCK_KEY),
            PutPayload::from(body.clone()),
            create,
        )
        .await
    {
        Ok(_) => Ok(true),
        Err(object_store::Error::AlreadyExists { .. }) => {
            let held: Option<Lock> = get_opt(store, LOCK_KEY)
                .await?
                .and_then(|b| serde_json::from_slice(&b).ok());
            match held {
                Some(l) if l.expires > opts.now => {
                    bail!(
                        "another gc holds {LOCK_KEY} ({}) until {}",
                        l.holder,
                        l.expires
                    )
                }
                _ => {
                    store
                        .put(&ObjPath::from(LOCK_KEY), PutPayload::from(body))
                        .await?;
                    Ok(true)
                }
            }
        }
        Err(object_store::Error::NotImplemented { .. })
        | Err(object_store::Error::NotSupported { .. }) => {
            crate::log("gc: the store has no conditional PUT; relying on a single CronJob");
            Ok(false)
        }
        Err(e) => Err(e.into()),
    }
}

pub async fn run(store: Arc<dyn ObjectStore>, opts: GcOptions) -> Result<GcReport> {
    let locked = if opts.dry_run {
        false
    } else {
        lock(&*store, &opts).await?
    };
    let res = sweep(&*store, &opts).await;
    if locked {
        let _ = store.delete(&ObjPath::from(LOCK_KEY)).await;
    }
    res
}

/// Every blob hash named by any manifest, and how many manifests there are.
async fn mark(store: &dyn ObjectStore) -> Result<(HashSet<String>, usize)> {
    let mut marked: HashSet<String> = HashSet::new();
    let mut count = 0;
    let manifests: Vec<_> = store
        .list(Some(&ObjPath::from("manifests")))
        .try_collect()
        .await
        .context("listing manifests/")?;
    for meta in manifests {
        let key = meta.location.to_string();
        if !key.ends_with(".json") {
            continue;
        }
        let bytes = store
            .get(&meta.location)
            .await
            .with_context(|| format!("reading {key}"))?
            .bytes()
            .await?;
        let m = Manifest::parse(&bytes)
            .map_err(|e| anyhow::anyhow!("{key} is not a readable manifest ({e}); not sweeping"))?;
        marked.extend(m.hashes().map(str::to_owned));
        count += 1;
    }
    Ok((marked, count))
}

async fn sweep(store: &dyn ObjectStore, opts: &GcOptions) -> Result<GcReport> {
    let grace = opts.grace.as_secs() as i64;
    let mut report = GcReport {
        dry_run: opts.dry_run,
        ..Default::default()
    };

    let (marked, manifests) = mark(store).await?;
    report.manifests = manifests;
    report.marked = marked.len();

    // Sweep.
    let mut state: State = get_opt(store, STATE_KEY)
        .await?
        .map(|b| serde_json::from_slice(&b))
        .transpose()
        .context("reading gc/state.json")?
        .unwrap_or_default();
    let blobs: Vec<_> = store
        .list(Some(&ObjPath::from("blobs")))
        .try_collect()
        .await
        .context("listing blobs/")?;
    let mut seen = HashSet::new();
    let mut doomed = Vec::new();
    for meta in blobs {
        let Some(hash) = meta.location.filename().map(str::to_owned) else {
            continue;
        };
        if !valid_hash(&hash) {
            continue;
        }
        report.blobs += 1;
        seen.insert(hash.clone());
        if marked.contains(&hash) {
            state.candidates.remove(&hash);
            continue;
        }
        let young = meta.last_modified.timestamp() > opts.now - grace;
        match state.candidates.get(&hash) {
            Some(first) if opts.now - first >= grace && !young => {
                doomed.push((hash, meta.location));
            }
            Some(_) => {}
            None => {
                state.candidates.insert(hash, opts.now);
                report.new_candidates += 1;
            }
        }
    }
    // A manifest may have landed since the mark: ployd-sync skips a blob
    // that exists. Mark again right before deleting and spare what it names.
    if !opts.dry_run && !doomed.is_empty() {
        let (again, _) = mark(store).await?;
        doomed.retain(|(h, _)| !again.contains(h));
    }
    for (hash, location) in doomed {
        if !opts.dry_run {
            store.delete(&location).await?;
            let enc = ObjPath::from(format!("encodings/{hash}.json"));
            match store.delete(&enc).await {
                Ok(()) | Err(object_store::Error::NotFound { .. }) => {}
                Err(e) => return Err(e.into()),
            }
            state.candidates.remove(&hash);
        }
        report.deleted.push(hash);
    }
    state.candidates.retain(|h, _| seen.contains(h));
    if !opts.dry_run {
        store
            .put(
                &ObjPath::from(STATE_KEY),
                PutPayload::from(serde_json::to_vec(&state)?),
            )
            .await
            .context("writing gc/state.json")?;
    }
    report.deleted.sort();
    Ok(report)
}
