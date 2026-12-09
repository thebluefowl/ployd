// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Runs testdata/conformance.json: history fallback, cache rules, ETags,
//! encodings, redirects, rewrites and headers.

mod common;

use std::collections::BTreeMap;

use common::*;
use ployd_edge::app::bootstrap;
use ployd_edge::routes::RouteTable;
use serde_json::Value;

const TABLE: &str = include_str!("../testdata/conformance.json");
const HOST: &str = "spa.example.test";

#[tokio::test]
async fn conformance_table() {
    let t: Value = serde_json::from_str(TABLE).unwrap();
    let store = store();
    let files: BTreeMap<String, String> = serde_json::from_value(t["files"].clone()).unwrap();
    let encodings: BTreeMap<String, BTreeMap<String, String>> =
        serde_json::from_value(t["encodings"].clone()).unwrap();
    let key = release(
        &store,
        &rel("conf"),
        &files,
        &encodings,
        t["manifest"].clone(),
    )
    .await;
    let etags: BTreeMap<String, String> = files
        .iter()
        .map(|(p, b)| {
            (
                p.clone(),
                format!("\"{}\"", blake3::hash(b.as_bytes()).to_hex()),
            )
        })
        .collect();
    let fill = |s: &str| {
        let mut out = s.to_owned();
        for (p, e) in &etags {
            out = out.replace(&format!("{{etag:{p}}}"), e);
        }
        out
    };

    let edge = bootstrap(store.clone(), None, 64 << 20, None)
        .await
        .unwrap();
    edge.routes.install(RouteTable::from_snapshot(snapshot(
        1,
        vec![spa_route(HOST, "env_1", &key, &[])],
    )));

    let cases = t["cases"].as_array().unwrap();
    let mut failures = Vec::new();
    for c in cases {
        let name = c["name"].as_str().unwrap();
        let method = c["method"].as_str().unwrap_or("GET");
        let host = c["host"].as_str().unwrap_or(HOST);
        let req_headers: Vec<(String, String)> = c["request"]
            .as_object()
            .map(|m| {
                m.iter()
                    .map(|(k, v)| (k.clone(), fill(v.as_str().unwrap())))
                    .collect()
            })
            .unwrap_or_default();
        let hdrs: Vec<(&str, &str)> = req_headers
            .iter()
            .map(|(k, v)| (k.as_str(), v.as_str()))
            .collect();
        let got = request(&edge, method, host, c["path"].as_str().unwrap(), &hdrs).await;
        let mut errs = Vec::new();
        let want = c["status"].as_u64().unwrap() as u16;
        if got.status.as_u16() != want {
            errs.push(format!("status {} want {want}", got.status));
        }
        if let Some(h) = c["headers"].as_object() {
            for (k, v) in h {
                let v = fill(v.as_str().unwrap());
                if got.header(k) != Some(v.as_str()) {
                    errs.push(format!("{k}: {:?} want {v:?}", got.header(k)));
                }
            }
        }
        for k in c["absent"].as_array().into_iter().flatten() {
            let k = k.as_str().unwrap();
            if got.headers.contains_key(k) {
                errs.push(format!("{k} present: {:?}", got.header(k)));
            }
        }
        if let Some(b) = c["body"].as_str()
            && got.text() != b
        {
            errs.push(format!("body {:?} want {b:?}", got.text()));
        }
        if let Some(b) = c["bodyContains"].as_str()
            && !got.text().contains(b)
        {
            errs.push(format!("body {:?} lacks {b:?}", got.text()));
        }
        if let Some(b) = c["bodyNotContains"].as_str()
            && got.text().contains(b)
        {
            errs.push(format!("body {:?} has {b:?}", got.text()));
        }
        if !errs.is_empty() {
            failures.push(format!("{name}: {}", errs.join("; ")));
        }
    }
    assert!(cases.len() >= 30);
    assert!(
        failures.is_empty(),
        "{} of {} cases failed:\n{}",
        failures.len(),
        cases.len(),
        failures.join("\n")
    );
}
