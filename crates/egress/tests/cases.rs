// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Runs internal/egress/testdata/cases.json, the table the Go package runs.

use std::collections::HashMap;
use std::io;
use std::net::{IpAddr, SocketAddr};
use std::sync::{Arc, Mutex};

use ployd_egress::{Cidr, Error, Guard, Policy, Resolver};
use serde_json::Value;

const CASES: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../internal/egress/testdata/cases.json"
));

struct FakeResolver {
    by_name: HashMap<String, Vec<IpAddr>>,
    seq: Option<Vec<Vec<IpAddr>>>,
    queries: Mutex<usize>,
}

impl Resolver for FakeResolver {
    fn lookup<'a>(
        &'a self,
        host: &'a str,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = io::Result<Vec<IpAddr>>> + Send + 'a>>
    {
        Box::pin(async move {
            let n = {
                let mut q = self.queries.lock().unwrap();
                *q += 1;
                *q
            };
            if let Some(seq) = &self.seq {
                return seq
                    .get(n - 1)
                    .cloned()
                    .ok_or_else(|| io::Error::other("no more answers"));
            }
            self.by_name
                .get(host)
                .cloned()
                .ok_or_else(|| io::Error::new(io::ErrorKind::NotFound, "no such host"))
        })
    }
}

fn strs(v: &Value) -> Vec<String> {
    v.as_array()
        .map(|a| a.iter().map(|s| s.as_str().unwrap().to_owned()).collect())
        .unwrap_or_default()
}

fn ips(v: &Value) -> Vec<IpAddr> {
    strs(v).iter().map(|s| s.parse().unwrap()).collect()
}

fn cidrs(v: &Value) -> Vec<Cidr> {
    strs(v).iter().map(|s| s.parse().unwrap()).collect()
}

async fn run(c: &Value) -> Result<(), String> {
    let name = c["name"].as_str().unwrap();
    let kind = c["kind"].as_str().unwrap();
    let by_name = c["dns"]
        .as_object()
        .map(|m| m.iter().map(|(k, v)| (k.clone(), ips(v))).collect())
        .unwrap_or_default();
    let seq = c["dns_seq"]
        .as_array()
        .map(|a| a.iter().map(ips).collect::<Vec<_>>());
    let resolver = Arc::new(FakeResolver {
        by_name,
        seq,
        queries: Mutex::new(0),
    });
    let p = &c["policy"];
    let policy = Policy {
        cluster_cidrs: cidrs(&p["cluster_cidrs"]),
        deny_cidrs: cidrs(&p["deny_cidrs"]),
        allow_hosts: strs(&p["allow_hosts"]),
        allow_host: None,
    };
    let guard = Guard::with_resolver(policy, resolver.clone());
    let mut dialed: Vec<SocketAddr> = Vec::new();
    let result: Result<(), Error> = match kind {
        "host" => guard.resolve(c["host"].as_str().unwrap()).await.map(|_| ()),
        "url" => guard.check_url(c["url"].as_str().unwrap()).await,
        "rebind" => {
            let r = guard
                .connect_with(c["host"].as_str().unwrap(), 80, |a| {
                    dialed.push(a);
                    async { Ok(()) }
                })
                .await;
            let q = *resolver.queries.lock().unwrap();
            if q != 1 {
                return Err(format!("{name}: resolver asked {q} times, want once"));
            }
            r
        }
        "redirect" => {
            let urls = strs(&c["urls"]);
            let max = usize::try_from(c["max_redirects"].as_u64().unwrap()).unwrap();
            let mut r = Ok(());
            for (i, u) in urls.iter().enumerate() {
                r = if i == 0 {
                    guard.check_url(u).await
                } else {
                    guard.check_redirect(i, max, u).await
                };
                if r.is_err() {
                    break;
                }
            }
            r
        }
        other => return Err(format!("{name}: unknown kind {other}")),
    };
    match (c["expect"].as_str().unwrap(), &result) {
        ("allow", Ok(())) => {}
        ("deny", Err(e)) => {
            let want = c["reason"].as_str().unwrap();
            match e.denied() {
                Some(d) if d.reason.as_str() == want => {}
                _ => return Err(format!("{name}: want deny {want}, got {e}")),
            }
        }
        (want, got) => return Err(format!("{name}: want {want}, got {got:?}")),
    }
    if let Some(d) = c["dial"].as_str() {
        let want = SocketAddr::new(d.parse().unwrap(), 80);
        if dialed != vec![want] {
            return Err(format!("{name}: dialed {dialed:?}, want only {want}"));
        }
    }
    Ok(())
}

#[tokio::test]
async fn shared_cases() {
    let table: Value = serde_json::from_str(CASES).unwrap();
    let cases = table["cases"].as_array().unwrap();
    assert!(cases.len() >= 50, "only {} cases", cases.len());
    let mut failures = Vec::new();
    for c in cases {
        if let Err(e) = run(c).await {
            failures.push(e);
        }
    }
    assert!(
        failures.is_empty(),
        "{} of {} cases failed:\n{}",
        failures.len(),
        cases.len(),
        failures.join("\n")
    );
}
