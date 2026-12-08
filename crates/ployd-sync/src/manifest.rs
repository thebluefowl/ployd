// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The SPA release manifest (`contracts/manifest.schema.json`) and the
//! optional input config that supplies its routes, headers, redirects,
//! fallback and public env.

use std::collections::{BTreeMap, BTreeSet};

use serde::{Deserialize, Deserializer, Serialize};

/// Precompressed variant of a file; its bytes are their own blob.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Encoding {
    pub encoding: String,
    pub hash: String,
    pub size: u64,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct FileEntry {
    pub hash: String,
    pub size: u64,
    pub content_type: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub encodings: Vec<Encoding>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Rewrite {
    pub source: String,
    pub destination: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HeaderRule {
    pub source: String,
    pub headers: BTreeMap<String, String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Redirect {
    pub source: String,
    pub destination: String,
    pub status: u16,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Manifest {
    pub version: u32,
    pub release_id: String,
    pub created_at: String,
    pub files: BTreeMap<String, FileEntry>,
    pub routes: Vec<Rewrite>,
    pub headers: Vec<HeaderRule>,
    pub redirects: Vec<Redirect>,
    pub fallback: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub public_env: Option<BTreeMap<String, String>>,
}

/// `--config <file>`: written by the builder from ployd.toml. Every field is
/// optional. `fallback` absent means "/index.html when the output has one,
/// else none"; `fallback: null` turns the history fallback off.
#[derive(Debug, Clone, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct SyncConfig {
    #[serde(default)]
    pub routes: Vec<Rewrite>,
    #[serde(default)]
    pub headers: Vec<HeaderRule>,
    #[serde(default)]
    pub redirects: Vec<Redirect>,
    #[serde(default, deserialize_with = "present")]
    pub fallback: Option<Option<String>>,
    #[serde(default)]
    pub public_env: Option<BTreeMap<String, String>>,
}

// Distinguishes `"fallback": null` (Some(None)) from a missing key (None).
fn present<'de, D: Deserializer<'de>>(d: D) -> Result<Option<Option<String>>, D::Error> {
    Option::<String>::deserialize(d).map(Some)
}

const REDIRECT_STATUSES: [u16; 5] = [301, 302, 303, 307, 308];

/// Checks a release id against the manifest schema (`rel_` + 26 of [0-9a-z]).
pub fn valid_release_id(id: &str) -> bool {
    id.strip_prefix("rel_").is_some_and(|rest| {
        rest.len() == 26
            && rest
                .bytes()
                .all(|b| b.is_ascii_digit() || b.is_ascii_lowercase())
    })
}

impl SyncConfig {
    /// Checks the rules the manifest schema imposes, so a bad config fails
    /// before anything is uploaded.
    pub fn validate(&self) -> Result<(), String> {
        let pattern = |what: &str, p: &str| {
            if p.starts_with('/') {
                Ok(())
            } else {
                Err(format!("{what} {p:?} must start with '/'"))
            }
        };
        for r in &self.routes {
            pattern("route source", &r.source)?;
            let d = &r.destination;
            if !(d.starts_with('/') || d.starts_with("http://") || d.starts_with("https://")) {
                return Err(format!(
                    "route destination {d:?} must be a path or an http(s) URL"
                ));
            }
        }
        for h in &self.headers {
            pattern("header source", &h.source)?;
            for name in h.headers.keys() {
                if name.is_empty() || !name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
                {
                    return Err(format!("header name {name:?} is not valid"));
                }
            }
        }
        for r in &self.redirects {
            pattern("redirect source", &r.source)?;
            if r.destination.is_empty() {
                return Err(format!("redirect {:?} has no destination", r.source));
            }
            if !REDIRECT_STATUSES.contains(&r.status) {
                return Err(format!(
                    "redirect {:?} status {} is not one of {REDIRECT_STATUSES:?}",
                    r.source, r.status
                ));
            }
        }
        if let Some(Some(f)) = &self.fallback {
            pattern("fallback", f)?;
        }
        if let Some(env) = &self.public_env {
            for k in env.keys() {
                let mut b = k.bytes();
                let ok = b
                    .next()
                    .is_some_and(|c| c.is_ascii_alphabetic() || c == b'_')
                    && b.all(|c| c.is_ascii_alphanumeric() || c == b'_');
                if !ok {
                    return Err(format!("publicEnv name {k:?} is not valid"));
                }
            }
        }
        Ok(())
    }

    /// The fallback the manifest gets, checked against the files it lists.
    pub fn resolve_fallback(&self, files: &BTreeSet<&str>) -> Result<Option<String>, String> {
        match &self.fallback {
            None => Ok(files
                .contains("/index.html")
                .then(|| "/index.html".to_owned())),
            Some(None) => Ok(None),
            Some(Some(f)) if files.contains(f.as_str()) => Ok(Some(f.clone())),
            Some(Some(f)) => Err(format!("fallback {f:?} is not a file in the output")),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn release_ids() {
        assert!(valid_release_id("rel_01jf3vc12b4c6d8e0f2g4h6j8k"));
        assert!(!valid_release_id("rel_01JF3VC12B4C6D8E0F2G4H6J8K"));
        assert!(!valid_release_id("rel_short"));
        assert!(!valid_release_id("01jf3vc12b4c6d8e0f2g4h6j8kxxxx"));
    }

    #[test]
    fn fallback_absent_null_and_set() {
        let files: BTreeSet<&str> = ["/index.html", "/app.html"].into();
        let c: SyncConfig = serde_json::from_str("{}").unwrap();
        assert_eq!(
            c.resolve_fallback(&files).unwrap().as_deref(),
            Some("/index.html")
        );
        assert_eq!(c.resolve_fallback(&BTreeSet::new()).unwrap(), None);
        let c: SyncConfig = serde_json::from_str(r#"{"fallback":null}"#).unwrap();
        assert_eq!(c.resolve_fallback(&files).unwrap(), None);
        let c: SyncConfig = serde_json::from_str(r#"{"fallback":"/app.html"}"#).unwrap();
        assert_eq!(
            c.resolve_fallback(&files).unwrap().as_deref(),
            Some("/app.html")
        );
        let c: SyncConfig = serde_json::from_str(r#"{"fallback":"/nope.html"}"#).unwrap();
        assert!(c.resolve_fallback(&files).is_err());
    }

    #[test]
    fn config_rejects_what_the_schema_rejects() {
        for bad in [
            r#"{"routes":[{"source":"api","destination":"/x"}]}"#,
            r#"{"routes":[{"source":"/api","destination":"ftp://x"}]}"#,
            r#"{"redirects":[{"source":"/a","destination":"/b","status":200}]}"#,
            r#"{"headers":[{"source":"/a","headers":{"Bad Name":"x"}}]}"#,
            r#"{"publicEnv":{"1X":"y"}}"#,
        ] {
            let c: SyncConfig = serde_json::from_str(bad).unwrap();
            assert!(c.validate().is_err(), "{bad} should be rejected");
        }
        assert!(serde_json::from_str::<SyncConfig>(r#"{"unknown":1}"#).is_err());
    }
}
