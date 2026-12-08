// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Helpers shared by the test files: a store wrapper that records writes and
//! can fail on demand, a generator for build outputs, and schema validation.
#![allow(dead_code)]

use std::fmt;
use std::path::Path;
use std::sync::{Arc, Mutex};

use async_trait::async_trait;
use futures::stream::BoxStream;
use object_store::path::Path as ObjPath;
use object_store::{
    CopyOptions, GetOptions, GetResult, ListResult, MultipartUpload, ObjectMeta, ObjectStore,
    PutMultipartOptions, PutOptions, PutPayload, PutResult, Result,
};

/// Wraps a store, records every write in order and fails writes whose key
/// contains `fail_on`.
#[derive(Debug)]
pub struct Recording {
    pub inner: Arc<dyn ObjectStore>,
    pub writes: Mutex<Vec<String>>,
    pub multipart: Mutex<Vec<String>>,
    pub fail_on: Mutex<Option<String>>,
}

impl Recording {
    pub fn new(inner: Arc<dyn ObjectStore>) -> Arc<Self> {
        Arc::new(Self {
            inner,
            writes: Mutex::default(),
            multipart: Mutex::default(),
            fail_on: Mutex::default(),
        })
    }
    pub fn take_writes(&self) -> Vec<String> {
        std::mem::take(&mut self.writes.lock().unwrap())
    }
    fn check(&self, location: &ObjPath) -> Result<()> {
        if let Some(f) = self.fail_on.lock().unwrap().as_deref()
            && location.as_ref().contains(f)
        {
            return Err(object_store::Error::Generic {
                store: "recording",
                source: "injected failure".into(),
            });
        }
        Ok(())
    }
}

impl fmt::Display for Recording {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "Recording({})", self.inner)
    }
}

#[async_trait]
impl ObjectStore for Recording {
    async fn put_opts(
        &self,
        location: &ObjPath,
        payload: PutPayload,
        opts: PutOptions,
    ) -> Result<PutResult> {
        self.check(location)?;
        self.writes.lock().unwrap().push(location.to_string());
        self.inner.put_opts(location, payload, opts).await
    }
    async fn put_multipart_opts(
        &self,
        location: &ObjPath,
        opts: PutMultipartOptions,
    ) -> Result<Box<dyn MultipartUpload>> {
        self.check(location)?;
        self.writes.lock().unwrap().push(location.to_string());
        self.multipart.lock().unwrap().push(location.to_string());
        self.inner.put_multipart_opts(location, opts).await
    }
    async fn get_opts(&self, location: &ObjPath, options: GetOptions) -> Result<GetResult> {
        self.inner.get_opts(location, options).await
    }
    fn delete_stream(
        &self,
        locations: BoxStream<'static, Result<ObjPath>>,
    ) -> BoxStream<'static, Result<ObjPath>> {
        self.inner.delete_stream(locations)
    }
    fn list(&self, prefix: Option<&ObjPath>) -> BoxStream<'static, Result<ObjectMeta>> {
        self.inner.list(prefix)
    }
    async fn list_with_delimiter(&self, prefix: Option<&ObjPath>) -> Result<ListResult> {
        self.inner.list_with_delimiter(prefix).await
    }
    async fn copy_opts(&self, from: &ObjPath, to: &ObjPath, options: CopyOptions) -> Result<()> {
        self.inner.copy_opts(from, to, options).await
    }
}

/// Deterministic pseudo-random bytes (xorshift64*).
pub fn noise(seed: u64, len: usize) -> Vec<u8> {
    let mut x = seed.wrapping_mul(0x9E37_79B9_7F4A_7C15) | 1;
    (0..len)
        .map(|_| {
            x ^= x >> 12;
            x ^= x << 25;
            x ^= x >> 27;
            (x.wrapping_mul(0x2545_F491_4F6C_DD1D) >> 56) as u8
        })
        .collect()
}

/// Text that compresses like real bundles do, unique per seed.
pub fn text(seed: u64, len: usize) -> Vec<u8> {
    let words = [
        "function", "return", "const", "export", "import", "=>", "{", "}", "this", "value",
    ];
    let n = noise(seed, len);
    let mut out = format!("/* {seed} */\n").into_bytes();
    let mut i = 0;
    while out.len() < len {
        out.extend_from_slice(words[(n[i % n.len()] % 10) as usize].as_bytes());
        out.push(if n[(i + 1) % n.len()] % 7 == 0 {
            b'\n'
        } else {
            b' '
        });
        i += 1;
    }
    out
}

/// Writes a build output of `count` files: an index.html plus JS, CSS, HTML
/// and PNG files in nested directories. Returns the relative paths.
pub fn make_dist(dir: &Path, count: usize) -> Vec<String> {
    let mut paths = vec!["index.html".to_owned()];
    std::fs::write(dir.join("index.html"), text(0, 600)).unwrap();
    for i in 1..count {
        let (rel, data) = match i % 10 {
            0..=5 => (
                format!("assets/js/{}/chunk-{i}.js", i % 20),
                text(i as u64, 2000 + (i * 37) % 6000),
            ),
            6 | 7 => (
                format!("assets/css/style-{i}.css"),
                text(i as u64 + 1_000_000, 1500 + (i * 13) % 3000),
            ),
            8 => (
                format!("img/{}/pic-{i}.png", i % 7),
                noise(i as u64, 1000 + (i * 101) % 8000),
            ),
            _ => (
                format!("pages/p-{i}.html"),
                text(i as u64 + 2_000_000, 800 + (i * 7) % 2000),
            ),
        };
        let p = dir.join(&rel);
        std::fs::create_dir_all(p.parent().unwrap()).unwrap();
        std::fs::write(p, data).unwrap();
        paths.push(rel);
    }
    paths
}

/// Validates a manifest against contracts/manifest.schema.json.
pub fn assert_valid_manifest(manifest: &serde_json::Value) {
    let schema_path =
        Path::new(env!("CARGO_MANIFEST_DIR")).join("../../contracts/manifest.schema.json");
    let schema: serde_json::Value =
        serde_json::from_slice(&std::fs::read(schema_path).unwrap()).unwrap();
    let v = jsonschema::validator_for(&schema).unwrap();
    let errors: Vec<String> = v
        .iter_errors(manifest)
        .map(|e| format!("{} at {}", e, e.instance_path()))
        .collect();
    assert!(errors.is_empty(), "manifest does not validate: {errors:#?}");
}
