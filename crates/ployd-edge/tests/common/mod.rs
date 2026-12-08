// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Test helpers: an in-memory object store with releases in it, and
//! in-process requests.

#![allow(dead_code)]

use std::collections::BTreeMap;
use std::sync::Arc;

use bytes::Bytes;
use http::{HeaderMap, Request, StatusCode};
use http_body_util::{BodyExt, Full};
use object_store::memory::InMemory;
use object_store::path::Path as ObjPath;
use object_store::{ObjectStore, ObjectStoreExt, PutPayload};
use ployd_edge::serve::Edge;
use ployd_proto::edge::v1 as pb;
use serde_json::{Value, json};

pub fn store() -> Arc<dyn ObjectStore> {
    Arc::new(InMemory::new())
}

pub async fn put(store: &Arc<dyn ObjectStore>, key: &str, bytes: impl Into<Bytes>) {
    store
        .put(&ObjPath::from(key), PutPayload::from(bytes.into()))
        .await
        .unwrap();
}

pub async fn put_blob(store: &Arc<dyn ObjectStore>, bytes: &[u8]) -> String {
    let hash = blake3::hash(bytes).to_hex().to_string();
    put(
        store,
        &format!("blobs/{hash}"),
        Bytes::copy_from_slice(bytes),
    )
    .await;
    hash
}

pub fn content_type(path: &str) -> &'static str {
    match path.rsplit('.').next() {
        Some("html") => "text/html; charset=utf-8",
        Some("js") => "text/javascript; charset=utf-8",
        Some("css") => "text/css; charset=utf-8",
        Some("json") => "application/json",
        Some("txt") => "text/plain; charset=utf-8",
        _ => "application/octet-stream",
    }
}

/// A release id the schema accepts, from a short tag.
pub fn rel(tag: &str) -> String {
    let mut s: String = tag
        .chars()
        .filter(|c| c.is_ascii_alphanumeric())
        .map(|c| c.to_ascii_lowercase())
        .collect();
    while s.len() < 26 {
        s.push('0');
    }
    s.truncate(26);
    format!("rel_{s}")
}

/// Uploads `files` (path → bytes) and `encodings` (path → {encoding →
/// bytes}) and writes `manifests/<rel>.json` with `extra` merged in
/// (routes, headers, redirects, fallback, publicEnv). Returns the key.
pub async fn release(
    store: &Arc<dyn ObjectStore>,
    release_id: &str,
    files: &BTreeMap<String, String>,
    encodings: &BTreeMap<String, BTreeMap<String, String>>,
    extra: Value,
) -> String {
    let mut entries = serde_json::Map::new();
    for (path, body) in files {
        let hash = put_blob(store, body.as_bytes()).await;
        let mut encs = Vec::new();
        if let Some(e) = encodings.get(path) {
            for (enc, b) in e {
                let h = put_blob(store, b.as_bytes()).await;
                encs.push(json!({"encoding": enc, "hash": h, "size": b.len()}));
            }
        }
        entries.insert(
            path.clone(),
            json!({"hash": hash, "size": body.len(), "contentType": content_type(path), "encodings": encs}),
        );
    }
    let mut m = json!({
        "version": 1,
        "releaseId": release_id,
        "createdAt": "2026-12-08T00:00:00Z",
        "files": entries,
        "routes": [],
        "headers": [],
        "redirects": [],
        "fallback": "/index.html",
    });
    if let Value::Object(extra) = extra {
        for (k, v) in extra {
            m[k] = v;
        }
    }
    let key = format!("manifests/{release_id}.json");
    put(store, &key, serde_json::to_vec(&m).unwrap()).await;
    key
}

pub fn files(pairs: &[(&str, &str)]) -> BTreeMap<String, String> {
    pairs
        .iter()
        .map(|(k, v)| ((*k).to_owned(), (*v).to_owned()))
        .collect()
}

pub fn spa_route(host: &str, env: &str, key: &str, previous: &[String]) -> pb::Route {
    pb::Route {
        hostname: host.into(),
        team_id: "team_1".into(),
        project_id: "prj_1".into(),
        environment_id: env.into(),
        kind: pb::EnvironmentKind::Production as i32,
        release_id: key
            .trim_start_matches("manifests/")
            .trim_end_matches(".json")
            .into(),
        target: Some(pb::route::Target::Spa(pb::SpaTarget {
            manifest_key: key.into(),
            previous_manifest_keys: previous.to_vec(),
        })),
        protection: None,
        rate_limit_rps: 0,
    }
}

pub fn snapshot(revision: u64, routes: Vec<pb::Route>) -> pb::RouteSnapshot {
    pb::RouteSnapshot {
        revision,
        routes,
        ..Default::default()
    }
}

pub struct Got {
    pub status: StatusCode,
    pub headers: HeaderMap,
    pub body: Bytes,
}

impl Got {
    pub fn text(&self) -> String {
        String::from_utf8_lossy(&self.body).into_owned()
    }
    pub fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).and_then(|v| v.to_str().ok())
    }
}

pub async fn request(
    edge: &Edge,
    method: &str,
    host: &str,
    path: &str,
    headers: &[(&str, &str)],
) -> Got {
    let mut b = Request::builder()
        .method(method)
        .uri(path)
        .header("host", host);
    for (k, v) in headers {
        b = b.header(*k, *v);
    }
    let resp = edge.handle(b.body(Full::new(Bytes::new())).unwrap()).await;
    let (parts, body) = resp.into_parts();
    Got {
        status: parts.status,
        headers: parts.headers,
        body: body.collect().await.unwrap().to_bytes(),
    }
}

pub async fn get(edge: &Edge, host: &str, path: &str) -> Got {
    request(edge, "GET", host, path, &[]).await
}
