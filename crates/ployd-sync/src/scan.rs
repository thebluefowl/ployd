// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Walks the output directory and hashes every file with BLAKE3, in parallel.

use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail};
use rayon::prelude::*;

/// Text assets at least this large get Brotli and gzip variants.
pub const MIN_COMPRESS_SIZE: u64 = 256;

#[derive(Debug, Clone)]
pub struct ScannedFile {
    /// URL path, e.g. `/assets/app.js`.
    pub url_path: String,
    pub fs_path: PathBuf,
    pub hash: String,
    pub size: u64,
    pub content_type: String,
}

impl ScannedFile {
    /// Whether precompressed variants are worth making for this file.
    pub fn wants_variants(&self) -> bool {
        self.size >= MIN_COMPRESS_SIZE && compressible(&self.content_type)
    }
}

/// Lowercase hex BLAKE3-256, the blob key.
pub fn hash_bytes(data: &[u8]) -> String {
    blake3::hash(data).to_hex().to_string()
}

/// Lists and hashes every regular file under `dir`, sorted by URL path.
/// Symlinks are not followed.
pub fn scan(dir: &Path) -> Result<Vec<ScannedFile>> {
    if !dir.is_dir() {
        bail!("{} is not a directory", dir.display());
    }
    let mut paths = Vec::new();
    for entry in walkdir::WalkDir::new(dir).follow_links(false) {
        let entry = entry.with_context(|| format!("walking {}", dir.display()))?;
        if !entry.file_type().is_file() {
            continue;
        }
        let rel = entry
            .path()
            .strip_prefix(dir)
            .expect("walkdir stays under dir");
        let mut url = String::new();
        for part in rel.components() {
            let s = part
                .as_os_str()
                .to_str()
                .with_context(|| format!("{} is not a UTF-8 path", entry.path().display()))?;
            url.push('/');
            url.push_str(s);
        }
        paths.push((url, entry.into_path()));
    }
    paths.sort();
    paths
        .into_par_iter()
        .map(|(url_path, fs_path)| {
            let file = std::fs::File::open(&fs_path)
                .with_context(|| format!("opening {}", fs_path.display()))?;
            let mut hasher = blake3::Hasher::new();
            hasher
                .update_reader(file)
                .with_context(|| format!("reading {}", fs_path.display()))?;
            let size = hasher.count();
            let content_type = content_type(&url_path);
            Ok(ScannedFile {
                url_path,
                fs_path,
                hash: hasher.finalize().to_hex().to_string(),
                size,
                content_type,
            })
        })
        .collect()
}

/// Content type by extension. Text types carry `charset=utf-8`; JavaScript
/// is `text/javascript` (RFC 9239).
pub fn content_type(path: &str) -> String {
    let ext = path
        .rsplit('/')
        .next()
        .and_then(|name| name.rsplit_once('.'))
        .map(|(_, e)| e.to_ascii_lowercase())
        .unwrap_or_default();
    let t = match ext.as_str() {
        "html" | "htm" => "text/html; charset=utf-8",
        "js" | "mjs" | "cjs" => "text/javascript; charset=utf-8",
        "css" => "text/css; charset=utf-8",
        "json" | "map" => "application/json",
        "webmanifest" => "application/manifest+json",
        "txt" => "text/plain; charset=utf-8",
        "md" => "text/markdown; charset=utf-8",
        "csv" => "text/csv; charset=utf-8",
        "xml" => "application/xml",
        "svg" => "image/svg+xml",
        "wasm" => "application/wasm",
        "png" => "image/png",
        "jpg" | "jpeg" => "image/jpeg",
        "gif" => "image/gif",
        "webp" => "image/webp",
        "avif" => "image/avif",
        "ico" => "image/x-icon",
        "woff" => "font/woff",
        "woff2" => "font/woff2",
        "ttf" => "font/ttf",
        "otf" => "font/otf",
        "eot" => "application/vnd.ms-fontobject",
        "pdf" => "application/pdf",
        "mp4" => "video/mp4",
        "webm" => "video/webm",
        "mp3" => "audio/mpeg",
        _ => "application/octet-stream",
    };
    t.to_owned()
}

/// Types that compress well (text, JSON, SVG, WebAssembly, uncompressed fonts).
pub fn compressible(content_type: &str) -> bool {
    let base = content_type.split(';').next().unwrap_or("").trim();
    base.starts_with("text/")
        || matches!(
            base,
            "application/json"
                | "application/manifest+json"
                | "application/xml"
                | "image/svg+xml"
                | "application/wasm"
                | "image/x-icon"
                | "font/ttf"
                | "font/otf"
                | "application/vnd.ms-fontobject"
        )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn types() {
        assert_eq!(content_type("/index.html"), "text/html; charset=utf-8");
        assert_eq!(content_type("/a/b.JS"), "text/javascript; charset=utf-8");
        assert_eq!(content_type("/Makefile"), "application/octet-stream");
        assert_eq!(content_type("/.well-known/x"), "application/octet-stream");
        assert!(compressible("text/css; charset=utf-8"));
        assert!(compressible("image/svg+xml"));
        assert!(!compressible("image/png"));
        assert!(!compressible("font/woff2"));
    }

    #[test]
    fn scans_nested_files_sorted() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::create_dir_all(dir.path().join("assets/x")).unwrap();
        std::fs::write(dir.path().join("index.html"), b"<p>hi</p>").unwrap();
        std::fs::write(dir.path().join("assets/x/a.js"), b"1").unwrap();
        let files = scan(dir.path()).unwrap();
        let urls: Vec<_> = files.iter().map(|f| f.url_path.as_str()).collect();
        assert_eq!(urls, ["/assets/x/a.js", "/index.html"]);
        assert_eq!(files[1].hash, hash_bytes(b"<p>hi</p>"));
        assert_eq!(files[1].size, 9);
    }
}
