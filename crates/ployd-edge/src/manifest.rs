// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The SPA release manifest as the edge reads it
//! (`contracts/manifest.schema.json`), and its path patterns.
//!
//! These types duplicate `ployd_sync::manifest` on purpose: the writer
//! rejects unknown fields, the reader must not (the contract only ever gains
//! optional fields), and the edge should not pull ployd-sync's upload stack.

use std::collections::BTreeMap;

use serde::Deserialize;

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
pub struct Encoding {
    pub encoding: String,
    pub hash: String,
    pub size: u64,
}

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct FileEntry {
    pub hash: String,
    pub size: u64,
    pub content_type: String,
    #[serde(default)]
    pub encodings: Vec<Encoding>,
}

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
pub struct Rewrite {
    pub source: String,
    pub destination: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
pub struct HeaderRule {
    pub source: String,
    pub headers: BTreeMap<String, String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
pub struct Redirect {
    pub source: String,
    pub destination: String,
    pub status: u16,
}

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Manifest {
    pub version: u32,
    pub release_id: String,
    #[serde(default)]
    pub files: BTreeMap<String, FileEntry>,
    #[serde(default)]
    pub routes: Vec<Rewrite>,
    #[serde(default)]
    pub headers: Vec<HeaderRule>,
    #[serde(default)]
    pub redirects: Vec<Redirect>,
    #[serde(default)]
    pub fallback: Option<String>,
    #[serde(default)]
    pub public_env: Option<BTreeMap<String, String>>,
}

impl Manifest {
    pub fn parse(bytes: &[u8]) -> Result<Self, String> {
        let m: Manifest = serde_json::from_slice(bytes).map_err(|e| e.to_string())?;
        if m.version != 1 {
            return Err(format!("manifest version {} is not supported", m.version));
        }
        Ok(m)
    }

    /// Every blob hash the manifest names (files and their variants).
    pub fn hashes(&self) -> impl Iterator<Item = &str> {
        self.files.values().flat_map(|f| {
            std::iter::once(f.hash.as_str()).chain(f.encodings.iter().map(|e| e.hash.as_str()))
        })
    }

    /// The runtime-public env, only when non-empty (decided D12: opt-in).
    pub fn public_env(&self) -> Option<&BTreeMap<String, String>> {
        self.public_env.as_ref().filter(|e| !e.is_empty())
    }
}

/// Named captures of a pattern match; `splat` holds what `*` matched.
pub type Params = Vec<(String, String)>;

/// Matches `path` against a manifest pattern: literal segments, `:name` for
/// one non-empty segment, `*` as the last segment for the rest (possibly
/// empty), captured as `splat`.
pub fn match_pattern(pattern: &str, path: &str) -> Option<Params> {
    let pat: Vec<&str> = pattern.trim_start_matches('/').split('/').collect();
    let segs: Vec<&str> = path.trim_start_matches('/').split('/').collect();
    let mut params = Params::new();
    for (i, p) in pat.iter().enumerate() {
        if *p == "*" && i == pat.len() - 1 {
            let rest = if i < segs.len() {
                segs[i..].join("/")
            } else {
                String::new()
            };
            params.push(("splat".into(), rest));
            return Some(params);
        }
        let s = segs.get(i)?;
        if let Some(name) = p.strip_prefix(':') {
            if s.is_empty() {
                return None;
            }
            params.push((name.to_owned(), (*s).to_owned()));
        } else if p != s {
            return None;
        }
    }
    (pat.len() == segs.len()).then_some(params)
}

/// Replaces `:name` and `:splat` in `dest` with the captured values. Longer
/// names are replaced first so `:id` does not eat `:identity`.
pub fn substitute(dest: &str, params: &Params) -> String {
    let mut sorted: Vec<&(String, String)> = params.iter().collect();
    sorted.sort_by_key(|(k, _)| std::cmp::Reverse(k.len()));
    let mut out = dest.to_owned();
    for (k, v) in sorted {
        out = out.replace(&format!(":{k}"), v);
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn patterns() {
        assert_eq!(match_pattern("/a/b", "/a/b"), Some(vec![]));
        assert_eq!(match_pattern("/a/b", "/a/c"), None);
        assert_eq!(match_pattern("/a/b", "/a/b/c"), None);
        let p = match_pattern("/u/:id/x", "/u/42/x").unwrap();
        assert_eq!(p, vec![("id".to_owned(), "42".to_owned())]);
        assert_eq!(match_pattern("/u/:id", "/u/"), None);
        let p = match_pattern("/api/*", "/api/v1/users").unwrap();
        assert_eq!(p, vec![("splat".to_owned(), "v1/users".to_owned())]);
        assert!(match_pattern("/api/*", "/api").is_some());
        assert!(match_pattern("/api/*", "/apix").is_none());
        assert!(match_pattern("/*", "/anything/at/all").is_some());
    }

    #[test]
    fn substitution() {
        let p = vec![
            ("id".to_owned(), "7".to_owned()),
            ("identity".to_owned(), "me".to_owned()),
            ("splat".to_owned(), "a/b".to_owned()),
        ];
        assert_eq!(substitute("/x/:identity/:id/:splat", &p), "/x/me/7/a/b");
    }

    #[test]
    fn reader_tolerates_new_fields() {
        let m = Manifest::parse(
            br#"{"version":1,"releaseId":"rel_x","files":{},"routes":[],"headers":[],
                "redirects":[],"fallback":null,"somethingNew":true}"#,
        )
        .unwrap();
        assert!(m.public_env().is_none());
    }
}
