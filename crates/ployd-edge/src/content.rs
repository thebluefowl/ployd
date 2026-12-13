// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Manifests and blobs from object storage, with an in-memory LRU and a
//! local disk cache. Both are content-addressed (a manifest key names one
//! release, a blob key its BLAKE3 hash), so nothing cached here ever goes
//! stale; the caches only need bounding.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::Ordering;
use std::sync::{Arc, Mutex};

use bytes::Bytes;
use object_store::path::Path as ObjPath;
use object_store::{ObjectStore, ObjectStoreExt};

use crate::lru::Lru;
use crate::manifest::Manifest;
use crate::metrics::Metrics;

#[derive(Debug)]
pub enum FetchError {
    NotFound(String),
    Invalid(String),
    Store(String),
}

impl std::fmt::Display for FetchError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            FetchError::NotFound(k) => write!(f, "{k}: not found"),
            FetchError::Invalid(e) => write!(f, "invalid: {e}"),
            FetchError::Store(e) => write!(f, "object store: {e}"),
        }
    }
}

impl std::error::Error for FetchError {}

pub struct Content {
    store: Arc<dyn ObjectStore>,
    manifests: Mutex<Lru<String, Arc<Manifest>>>,
    blobs: Mutex<Lru<String, Bytes>>,
    /// One fetch per key at a time; the others wait and then hit the cache.
    gates: Mutex<HashMap<String, Arc<tokio::sync::Mutex<()>>>>,
    /// `<state>/blobs` and `<state>/manifests`, when a state dir is set.
    disk: Option<PathBuf>,
    metrics: Arc<Metrics>,
}

pub fn valid_hash(h: &str) -> bool {
    h.len() == 64
        && h.bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

/// Object keys the edge reads are made of these characters only, so a key
/// from the route map can never step out of the cache directory.
pub fn valid_key(k: &str) -> bool {
    !k.is_empty()
        && !k.contains("..")
        && !k.starts_with('/')
        && k.bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.' | b'/'))
}

impl Content {
    pub fn new(
        store: Arc<dyn ObjectStore>,
        state_dir: Option<&Path>,
        memory_bytes: usize,
        metrics: Arc<Metrics>,
    ) -> Self {
        let disk = state_dir.map(|d| d.join("cache"));
        if let Some(d) = &disk {
            for sub in ["blobs", "manifests"] {
                if let Err(e) = std::fs::create_dir_all(d.join(sub)) {
                    crate::log(&format!("disk cache {}: {e}", d.display()));
                }
            }
        }
        Content {
            store,
            manifests: Mutex::new(Lru::new(1024)),
            blobs: Mutex::new(Lru::new(memory_bytes)),
            gates: Mutex::new(HashMap::new()),
            disk,
            metrics,
        }
    }

    pub fn store(&self) -> &Arc<dyn ObjectStore> {
        &self.store
    }

    pub async fn manifest(&self, key: &str) -> Result<Arc<Manifest>, FetchError> {
        if let Some(m) = self.manifests.lock().unwrap().get(key) {
            return Ok(m);
        }
        if !valid_key(key) {
            return Err(FetchError::Invalid(format!("manifest key {key:?}")));
        }
        let gate = self.gate(key);
        let _held = gate.lock().await;
        let res = self.load_manifest(key).await;
        self.gates.lock().unwrap().remove(key);
        res
    }

    fn gate(&self, key: &str) -> Arc<tokio::sync::Mutex<()>> {
        let mut g = self.gates.lock().unwrap();
        Arc::clone(g.entry(key.to_owned()).or_default())
    }

    async fn load_manifest(&self, key: &str) -> Result<Arc<Manifest>, FetchError> {
        if let Some(m) = self.manifests.lock().unwrap().get(key) {
            return Ok(m);
        }
        let disk = self
            .disk
            .as_ref()
            .map(|d| d.join("manifests").join(key.replace('/', "_")));
        let mut bytes = None;
        if let Some(p) = &disk
            && let Ok(b) = tokio::fs::read(p).await
        {
            bytes = Some(Bytes::from(b));
        }
        let from_store = bytes.is_none();
        let bytes = match bytes {
            Some(b) => b,
            None => self.get(key).await?,
        };
        let m = Arc::new(Manifest::parse(&bytes).map_err(FetchError::Invalid)?);
        if from_store && let Some(p) = disk {
            write_atomic(p, bytes);
        }
        self.manifests
            .lock()
            .unwrap()
            .insert(key.to_owned(), Arc::clone(&m), 1);
        Ok(m)
    }

    /// Forgets a cached manifest (Invalidate). Disk copies stay: a manifest
    /// key names one release and its bytes never change.
    pub fn forget_manifest(&self, key: &str) {
        self.manifests.lock().unwrap().remove(key);
    }

    /// The bytes of `blobs/<hash>`, checked against the hash.
    pub async fn blob(&self, hash: &str) -> Result<Bytes, FetchError> {
        if let Some(b) = self.blobs.lock().unwrap().get(hash) {
            self.metrics.cache_memory.fetch_add(1, Ordering::Relaxed);
            return Ok(b);
        }
        if !valid_hash(hash) {
            return Err(FetchError::Invalid(format!("blob hash {hash:?}")));
        }
        let gate = self.gate(hash);
        let _held = gate.lock().await;
        let res = self.load_blob(hash).await;
        self.gates.lock().unwrap().remove(hash);
        res
    }

    async fn load_blob(&self, hash: &str) -> Result<Bytes, FetchError> {
        if let Some(b) = self.blobs.lock().unwrap().get(hash) {
            self.metrics.cache_memory.fetch_add(1, Ordering::Relaxed);
            return Ok(b);
        }
        let disk = self.disk.as_ref().map(|d| d.join("blobs").join(hash));
        if let Some(p) = &disk
            && let Ok(b) = tokio::fs::read(p).await
        {
            let b = Bytes::from(b);
            if blake3::hash(&b).to_hex().as_str() == hash {
                self.metrics.cache_disk.fetch_add(1, Ordering::Relaxed);
                self.remember(hash, b.clone());
                return Ok(b);
            }
            let _ = tokio::fs::remove_file(p).await;
        }
        let b = self.get(&format!("blobs/{hash}")).await?;
        if blake3::hash(&b).to_hex().as_str() != hash {
            return Err(FetchError::Invalid(format!(
                "blob {hash} does not match its hash"
            )));
        }
        self.metrics.cache_store.fetch_add(1, Ordering::Relaxed);
        if let Some(p) = disk {
            write_atomic(p, b.clone());
        }
        self.remember(hash, b.clone());
        Ok(b)
    }

    fn remember(&self, hash: &str, b: Bytes) {
        let len = b.len();
        self.blobs.lock().unwrap().insert(hash.to_owned(), b, len);
    }

    async fn get(&self, key: &str) -> Result<Bytes, FetchError> {
        let res = async { self.store.get(&ObjPath::from(key)).await?.bytes().await }.await;
        res.map_err(|e| match e {
            object_store::Error::NotFound { .. } => FetchError::NotFound(key.to_owned()),
            e => {
                self.metrics.store_errors.fetch_add(1, Ordering::Relaxed);
                FetchError::Store(e.to_string())
            }
        })
    }

    /// Keeps the disk cache under `max_bytes` by removing the files read
    /// least recently (by modification time; a hit does not touch it, so
    /// this is closer to FIFO, which is fine for immutable blobs).
    pub fn trim_disk(&self, max_bytes: u64) {
        let Some(d) = &self.disk else { return };
        let mut files: Vec<(std::time::SystemTime, u64, PathBuf)> = Vec::new();
        for sub in ["blobs", "manifests"] {
            let Ok(rd) = std::fs::read_dir(d.join(sub)) else {
                continue;
            };
            for e in rd.flatten() {
                if let Ok(md) = e.metadata()
                    && md.is_file()
                {
                    let t = md.modified().unwrap_or(std::time::UNIX_EPOCH);
                    files.push((t, md.len(), e.path()));
                }
            }
        }
        let mut total: u64 = files.iter().map(|f| f.1).sum();
        if total <= max_bytes {
            return;
        }
        files.sort();
        for (_, len, p) in files {
            if total <= max_bytes {
                break;
            }
            if std::fs::remove_file(&p).is_ok() {
                total -= len;
            }
        }
    }
}

/// Writes `bytes` to `path` through a temporary file and a rename, in the
/// background; a failure only costs a later cache miss.
fn write_atomic(path: PathBuf, bytes: Bytes) {
    tokio::spawn(async move {
        static N: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
        let n = N.fetch_add(1, Ordering::Relaxed);
        let tmp = path.with_extension(format!("tmp.{}.{n}", std::process::id()));
        let res = async {
            tokio::fs::write(&tmp, &bytes).await?;
            tokio::fs::rename(&tmp, &path).await
        }
        .await;
        if res.is_err() {
            let _ = tokio::fs::remove_file(&tmp).await;
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn keys_and_hashes() {
        assert!(valid_key("manifests/rel_abc.json"));
        assert!(!valid_key("manifests/../etc/passwd"));
        assert!(!valid_key("/abs"));
        assert!(!valid_key("a b"));
        assert!(valid_hash(&"a".repeat(64)));
        assert!(!valid_hash(&"A".repeat(64)));
        assert!(!valid_hash("abc"));
    }
}
