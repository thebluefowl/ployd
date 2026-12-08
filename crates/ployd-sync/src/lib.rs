// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! ployd-sync uploads an SPA build output to content-addressed object storage
//! and then writes the release manifest (`contracts/manifest.schema.json`).
//!
//! Object layout in the bucket:
//! - `blobs/<blake3>`: every file, and every precompressed variant, under the
//!   BLAKE3 hash of its own bytes.
//! - `encodings/<blake3>.json`: for a text asset, the variants made from the
//!   blob `<blake3>` (`[{encoding, hash, size}]`, possibly empty). Written
//!   after the blob and its variants are stored, so its presence means all of
//!   them are; it lets a re-run skip compressing unchanged files. An internal
//!   cache of ployd-sync, not part of the shared contract.
//! - `manifests/<release-id>.json`: written last, with one PUT, only after
//!   every blob it names is stored. An S3 PUT is atomic (readers see the whole
//!   object or nothing), so a reader never sees a manifest naming a missing
//!   blob. Re-running a release overwrites its manifest with the same files.

pub mod encode;
pub mod manifest;
pub mod scan;
pub mod store;

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Instant;

use anyhow::{Context, Result, anyhow, bail};
use bytes::Bytes;
use futures::{StreamExt, TryStreamExt};
use object_store::path::Path as ObjPath;
use object_store::{
    Attribute, Attributes, ObjectStore, ObjectStoreExt, PutOptions, PutPayload, WriteMultipart,
};
use serde::Serialize;
use tokio::io::AsyncReadExt;

use crate::manifest::{Encoding, FileEntry, Manifest, SyncConfig, valid_release_id};
use crate::scan::ScannedFile;

/// Files at least this large are sent as parallel multipart uploads.
pub const MULTIPART_THRESHOLD: u64 = 16 * 1024 * 1024;
/// Part size for multipart uploads.
pub const PART_SIZE: usize = 8 * 1024 * 1024;
/// Parts of one file in flight at once.
pub const PARTS_IN_FLIGHT: usize = 8;

pub struct SyncOptions {
    pub dir: PathBuf,
    pub release_id: String,
    pub config: SyncConfig,
    /// Blobs checked or uploaded at once.
    pub concurrency: usize,
}

/// The one-line JSON the CLI prints.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Summary {
    pub release_id: String,
    /// Files in the manifest.
    pub files: u64,
    /// Blobs uploaded (files and variants).
    pub uploaded: u64,
    /// Blobs already in storage and not uploaded again.
    pub skipped: u64,
    /// Bytes of the blobs uploaded.
    pub bytes: u64,
    pub ms: u64,
}

#[derive(Default)]
struct Counters {
    uploaded: AtomicU64,
    skipped: AtomicU64,
    bytes: AtomicU64,
}

pub fn blob_path(hash: &str) -> ObjPath {
    ObjPath::from(format!("blobs/{hash}"))
}

pub fn encodings_path(hash: &str) -> ObjPath {
    ObjPath::from(format!("encodings/{hash}.json"))
}

pub fn manifest_path(release_id: &str) -> ObjPath {
    ObjPath::from(format!("manifests/{release_id}.json"))
}

/// Uploads `opts.dir` and writes `manifests/<release-id>.json`. Fails, with no
/// manifest written, if any blob fails.
pub async fn sync(store: Arc<dyn ObjectStore>, opts: SyncOptions) -> Result<(Manifest, Summary)> {
    let started = Instant::now();
    if !valid_release_id(&opts.release_id) {
        bail!(
            "release id {:?} must be rel_ followed by 26 of [0-9a-z]",
            opts.release_id
        );
    }
    opts.config.validate().map_err(|e| anyhow!("config: {e}"))?;

    let dir = opts.dir.clone();
    let files = tokio::task::spawn_blocking(move || scan::scan(&dir))
        .await
        .context("scan task")??;
    let names: BTreeSet<&str> = files.iter().map(|f| f.url_path.as_str()).collect();
    let fallback = opts
        .config
        .resolve_fallback(&names)
        .map_err(|e| anyhow!("config: {e}"))?;

    // One task per distinct content; identical files share a blob.
    let mut unique: HashMap<&str, &ScannedFile> = HashMap::new();
    for f in &files {
        let e = unique.entry(f.hash.as_str()).or_insert(f);
        if f.wants_variants() && !e.wants_variants() {
            *e = f;
        }
    }
    let counters = Arc::new(Counters::default());
    let encodings: HashMap<String, Vec<Encoding>> = futures::stream::iter(unique.into_values())
        .map(|f| {
            let store = Arc::clone(&store);
            let counters = Arc::clone(&counters);
            let f = f.clone();
            async move {
                let encs = store_file(&*store, &f, &counters)
                    .await
                    .with_context(|| format!("uploading {}", f.url_path))?;
                Ok::<_, anyhow::Error>((f.hash, encs))
            }
        })
        .buffer_unordered(opts.concurrency.max(1))
        .try_collect()
        .await?;

    let mut out = BTreeMap::new();
    for f in &files {
        let encs = if f.wants_variants() {
            encodings.get(&f.hash).cloned().unwrap_or_default()
        } else {
            Vec::new()
        };
        out.insert(
            f.url_path.clone(),
            FileEntry {
                hash: f.hash.clone(),
                size: f.size,
                content_type: f.content_type.clone(),
                encodings: encs,
            },
        );
    }
    let config = opts.config;
    let manifest = Manifest {
        version: 1,
        release_id: opts.release_id.clone(),
        created_at: time::OffsetDateTime::now_utc()
            .replace_nanosecond(0)
            .expect("0 is a valid nanosecond")
            .format(&time::format_description::well_known::Rfc3339)
            .context("formatting createdAt")?,
        files: out,
        routes: config.routes,
        headers: config.headers,
        redirects: config.redirects,
        fallback,
        public_env: config.public_env,
    };

    // Last, and only now that every blob is stored.
    let body = serde_json::to_vec_pretty(&manifest).context("encoding manifest")?;
    let mut attrs = Attributes::new();
    attrs.insert(Attribute::ContentType, "application/json".into());
    store
        .put_opts(
            &manifest_path(&opts.release_id),
            PutPayload::from(body),
            PutOptions {
                attributes: attrs,
                ..Default::default()
            },
        )
        .await
        .context("writing manifest")?;

    let summary = Summary {
        release_id: opts.release_id,
        files: files.len() as u64,
        uploaded: counters.uploaded.load(Ordering::Relaxed),
        skipped: counters.skipped.load(Ordering::Relaxed),
        bytes: counters.bytes.load(Ordering::Relaxed),
        ms: started.elapsed().as_millis() as u64,
    };
    Ok((manifest, summary))
}

/// Makes sure the file's blob (and, for text, its variants) is stored and
/// returns the variants.
async fn store_file(
    store: &dyn ObjectStore,
    f: &ScannedFile,
    counters: &Counters,
) -> Result<Vec<Encoding>> {
    if !f.wants_variants() {
        if exists(store, &blob_path(&f.hash)).await? {
            counters.skipped.fetch_add(1, Ordering::Relaxed);
        } else if f.size >= MULTIPART_THRESHOLD {
            upload_large(store, f, counters).await?;
        } else {
            let data = read_checked(f).await?;
            put_blob(store, &f.hash, data, counters).await?;
        }
        return Ok(Vec::new());
    }

    // Text asset: one GET tells whether the blob and its variants are stored.
    match store.get(&encodings_path(&f.hash)).await {
        Ok(r) => {
            let raw = r.bytes().await?;
            let encs: Vec<Encoding> = serde_json::from_slice(&raw)
                .with_context(|| format!("reading {}", encodings_path(&f.hash)))?;
            counters
                .skipped
                .fetch_add(1 + encs.len() as u64, Ordering::Relaxed);
            return Ok(encs);
        }
        Err(object_store::Error::NotFound { .. }) => {}
        Err(e) => return Err(e.into()),
    }

    let data = read_checked(f).await?;
    let for_compress = data.clone();
    let variants = tokio::task::spawn_blocking(move || {
        encode::variants(&for_compress)
            .into_iter()
            .map(|(name, v)| (name, scan::hash_bytes(&v), Bytes::from(v)))
            .collect::<Vec<_>>()
    })
    .await
    .context("compression task")?;

    put_blob_if_missing(store, &f.hash, data, counters).await?;
    let mut encs = Vec::with_capacity(variants.len());
    for (name, hash, v) in variants {
        encs.push(Encoding {
            encoding: name.to_owned(),
            hash: hash.clone(),
            size: v.len() as u64,
        });
        put_blob_if_missing(store, &hash, v, counters).await?;
    }
    let side = serde_json::to_vec(&encs)?;
    store
        .put(&encodings_path(&f.hash), PutPayload::from(side))
        .await
        .context("writing encodings record")?;
    Ok(encs)
}

async fn exists(store: &dyn ObjectStore, path: &ObjPath) -> Result<bool> {
    match store.head(path).await {
        Ok(_) => Ok(true),
        Err(object_store::Error::NotFound { .. }) => Ok(false),
        Err(e) => Err(e.into()),
    }
}

/// Reads a file and checks it still has the hash the scan found.
async fn read_checked(f: &ScannedFile) -> Result<Bytes> {
    let data = tokio::fs::read(&f.fs_path)
        .await
        .with_context(|| format!("reading {}", f.fs_path.display()))?;
    if scan::hash_bytes(&data) != f.hash {
        bail!("{} changed while syncing", f.fs_path.display());
    }
    Ok(Bytes::from(data))
}

async fn put_blob_if_missing(
    store: &dyn ObjectStore,
    hash: &str,
    data: Bytes,
    counters: &Counters,
) -> Result<()> {
    if exists(store, &blob_path(hash)).await? {
        counters.skipped.fetch_add(1, Ordering::Relaxed);
        return Ok(());
    }
    put_blob(store, hash, data, counters).await
}

async fn put_blob(
    store: &dyn ObjectStore,
    hash: &str,
    data: Bytes,
    counters: &Counters,
) -> Result<()> {
    let len = data.len() as u64;
    store
        .put(&blob_path(hash), PutPayload::from(data))
        .await
        .with_context(|| format!("writing blob {hash}"))?;
    counters.uploaded.fetch_add(1, Ordering::Relaxed);
    counters.bytes.fetch_add(len, Ordering::Relaxed);
    Ok(())
}

/// Streams a large file as a multipart upload with several parts in flight,
/// hashing as it reads; aborts the upload if the file changed.
async fn upload_large(store: &dyn ObjectStore, f: &ScannedFile, counters: &Counters) -> Result<()> {
    let upload = store
        .put_multipart(&blob_path(&f.hash))
        .await
        .with_context(|| format!("starting multipart upload of {}", f.hash))?;
    let mut writer = WriteMultipart::new_with_chunk_size(upload, PART_SIZE);
    let mut file = tokio::fs::File::open(&f.fs_path)
        .await
        .with_context(|| format!("opening {}", f.fs_path.display()))?;
    let mut hasher = blake3::Hasher::new();
    let mut buf = vec![0u8; 1024 * 1024];
    let mut total = 0u64;
    loop {
        let n = match file.read(&mut buf).await {
            Ok(n) => n,
            Err(e) => {
                let _ = writer.abort().await;
                return Err(e).with_context(|| format!("reading {}", f.fs_path.display()));
            }
        };
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
        total += n as u64;
        if let Err(e) = writer.wait_for_capacity(PARTS_IN_FLIGHT).await {
            let _ = writer.abort().await;
            return Err(e.into());
        }
        writer.write(&buf[..n]);
    }
    if hasher.finalize().to_hex().as_str() != f.hash {
        let _ = writer.abort().await;
        bail!("{} changed while syncing", f.fs_path.display());
    }
    writer
        .finish()
        .await
        .with_context(|| format!("finishing multipart upload of {}", f.hash))?;
    counters.uploaded.fetch_add(1, Ordering::Relaxed);
    counters.bytes.fetch_add(total, Ordering::Relaxed);
    Ok(())
}
