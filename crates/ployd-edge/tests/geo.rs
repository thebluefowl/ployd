// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Geo headers (WP-16): a MaxMind-format country database written here
//! (no third-party database in the repository), looked up for the last
//! X-Forwarded-For entry and put on proxied requests; without a database
//! no geo header at all, and a client's own header never passes.

mod common;

use std::collections::BTreeMap;
use std::convert::Infallible;
use std::io;
use std::net::{IpAddr, SocketAddr};
use std::sync::Arc;

use bytes::Bytes;
use common::*;
use http::{HeaderMap, Request, Response};
use http_body_util::Full;
use hyper::body::Incoming;
use hyper::service::service_fn;
use hyper_util::rt::{TokioExecutor, TokioIo};
use ployd_edge::app::bootstrap_with_geo;
use ployd_edge::geo::{COUNTRY_HEADER, Geo, client_ip};
use ployd_edge::routes::RouteTable;
use ployd_egress::{Guard, Policy, Resolver};
use serde_json::json;

// --- a minimal MaxMind DB writer (format 2.0, IPv4, 24-bit records) ---

fn ctrl(out: &mut Vec<u8>, kind: u8, size: usize) {
    assert!(size < 29);
    if kind <= 7 {
        out.push((kind << 5) | size as u8);
    } else {
        out.push(size as u8);
        out.push(kind - 7);
    }
}

fn string(out: &mut Vec<u8>, s: &str) {
    ctrl(out, 2, s.len());
    out.extend_from_slice(s.as_bytes());
}

fn uint(out: &mut Vec<u8>, kind: u8, v: u64) {
    let b = v.to_be_bytes();
    let first = b.iter().position(|&x| x != 0).unwrap_or(b.len());
    ctrl(out, kind, b.len() - first);
    out.extend_from_slice(&b[first..]);
}

fn map(out: &mut Vec<u8>, n: usize) {
    ctrl(out, 7, n);
}

/// A database where 1.0.0.0/8 is `country` and 2.0.0.0/8 has no country;
/// everything else is unknown.
fn country_db(country: &str) -> Vec<u8> {
    // Data section: [0] {country: {iso_code: <c>}}, then {continent: {code: EU}}.
    let mut data = Vec::new();
    map(&mut data, 1);
    string(&mut data, "country");
    map(&mut data, 1);
    string(&mut data, "iso_code");
    string(&mut data, country);
    let other = data.len();
    map(&mut data, 1);
    string(&mut data, "continent");
    map(&mut data, 1);
    string(&mut data, "code");
    string(&mut data, "EU");

    // Search tree over the first 8 bits: nodes 0..7 follow 0000 0001 or
    // 0000 0010; every other branch is "not found".
    const NODES: u32 = 8;
    let none = NODES;
    let ptr = |off: usize| NODES + 16 + off as u32;
    let mut tree = Vec::new();
    let mut push = |l: u32, r: u32| {
        tree.extend_from_slice(&l.to_be_bytes()[1..]);
        tree.extend_from_slice(&r.to_be_bytes()[1..]);
    };
    for i in 0..6 {
        push(i + 1, none); // bits 1..6 are 0
    }
    push(7, ptr(other)); // bit 7: 0 → node 7, 1 → 2.0.0.0/8 (no country)
    push(none, ptr(0)); // bit 8: 1 → 1.0.0.0/8

    let mut db = tree;
    db.extend_from_slice(&[0u8; 16]);
    db.extend_from_slice(&data);
    db.extend_from_slice(b"\xAB\xCD\xEFMaxMind.com");
    let mut meta = Vec::new();
    map(&mut meta, 9);
    string(&mut meta, "binary_format_major_version");
    uint(&mut meta, 5, 2);
    string(&mut meta, "binary_format_minor_version");
    uint(&mut meta, 5, 0);
    string(&mut meta, "build_epoch");
    uint(&mut meta, 9, 1_765_000_000);
    string(&mut meta, "database_type");
    string(&mut meta, "Ployd-Test-Country");
    string(&mut meta, "description");
    map(&mut meta, 0);
    string(&mut meta, "ip_version");
    uint(&mut meta, 5, 4);
    string(&mut meta, "languages");
    ctrl(&mut meta, 11, 0);
    string(&mut meta, "node_count");
    uint(&mut meta, 6, NODES as u64);
    string(&mut meta, "record_size");
    uint(&mut meta, 5, 24);
    db.extend_from_slice(&meta);
    db
}

fn headers(pairs: &[(&str, &str)]) -> HeaderMap {
    let mut h = HeaderMap::new();
    for (k, v) in pairs {
        h.append(
            http::HeaderName::from_bytes(k.as_bytes()).unwrap(),
            v.parse().unwrap(),
        );
    }
    h
}

#[test]
fn looks_up_the_country() {
    let geo = Geo::from_bytes(country_db("sg")).unwrap();
    assert_eq!(
        geo.country("1.2.3.4".parse().unwrap()).as_deref(),
        Some("SG")
    );
    assert_eq!(
        geo.country("2.2.3.4".parse().unwrap()),
        None,
        "no country in the record"
    );
    assert_eq!(
        geo.country("9.9.9.9".parse().unwrap()),
        None,
        "not in the database"
    );
}

#[test]
fn the_client_is_the_last_forwarded_for_entry() {
    let h = headers(&[
        ("x-forwarded-for", "9.9.9.9, 1.1.1.1"),
        ("x-forwarded-for", "1.2.3.4"),
    ]);
    assert_eq!(client_ip(&h), Some("1.2.3.4".parse::<IpAddr>().unwrap()));
    assert_eq!(client_ip(&headers(&[("x-forwarded-for", "junk")])), None);
    assert_eq!(client_ip(&HeaderMap::new()), None);
}

#[test]
fn apply_sets_or_removes_the_header() {
    let geo = Geo::from_bytes(country_db("SG")).unwrap();
    // A forged header is replaced by the lookup...
    let mut h = headers(&[(COUNTRY_HEADER, "US"), ("x-forwarded-for", "1.2.3.4")]);
    geo.apply(&mut h);
    assert_eq!(h.get(COUNTRY_HEADER).unwrap(), "SG");
    // ...and dropped when the lookup finds nothing,
    let mut h = headers(&[(COUNTRY_HEADER, "US"), ("x-forwarded-for", "9.9.9.9")]);
    geo.apply(&mut h);
    assert!(h.get(COUNTRY_HEADER).is_none());
    // or when there is no database.
    let mut h = headers(&[(COUNTRY_HEADER, "US"), ("x-forwarded-for", "1.2.3.4")]);
    Geo::none().apply(&mut h);
    assert!(h.get(COUNTRY_HEADER).is_none());
}

#[test]
fn a_missing_or_bad_database_means_no_geo() {
    assert!(!Geo::open(None).enabled());
    assert!(!Geo::open(Some(std::path::Path::new("/nonexistent/geo.mmdb"))).enabled());
    let dir = tempfile::tempdir().unwrap();
    let bad = dir.path().join("bad.mmdb");
    std::fs::write(&bad, b"not a database").unwrap();
    assert!(!Geo::open(Some(&bad)).enabled());
    let good = dir.path().join("good.mmdb");
    std::fs::write(&good, country_db("DE")).unwrap();
    assert!(Geo::open(Some(&good)).enabled());
}

struct FakeDns(BTreeMap<String, Vec<IpAddr>>);

impl Resolver for FakeDns {
    fn lookup<'a>(
        &'a self,
        host: &'a str,
    ) -> std::pin::Pin<Box<dyn std::future::Future<Output = io::Result<Vec<IpAddr>>> + Send + 'a>>
    {
        Box::pin(async move {
            self.0
                .get(host)
                .cloned()
                .ok_or_else(|| io::Error::new(io::ErrorKind::NotFound, "no such host"))
        })
    }
}

/// An upstream that answers with the geo header it was sent.
async fn upstream() -> SocketAddr {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        loop {
            let (stream, _) = listener.accept().await.unwrap();
            let svc = service_fn(|req: Request<Incoming>| async move {
                let c = req
                    .headers()
                    .get(COUNTRY_HEADER)
                    .map(|v| v.to_str().unwrap().to_owned())
                    .unwrap_or_else(|| "-".into());
                Ok::<_, Infallible>(Response::new(Full::new(Bytes::from(c))))
            });
            tokio::spawn(async move {
                let _ = hyper_util::server::conn::auto::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });
    addr
}

async fn edge_with(geo: Geo) -> Arc<ployd_edge::serve::Edge> {
    let addr = upstream().await;
    let store = store();
    let key = release(
        &store,
        &rel("geo"),
        &files(&[("/index.html", "<html></html>")]),
        &BTreeMap::new(),
        json!({"routes": [
            {"source": "/api/*", "destination": format!("http://upstream.test:{}/:splat", addr.port())}
        ]}),
    )
    .await;
    let dns = FakeDns([("upstream.test".to_owned(), vec![addr.ip()])].into());
    let guard = Guard::with_resolver(
        Policy {
            allow_hosts: vec!["upstream.test".into()],
            ..Default::default()
        },
        Arc::new(dns),
    );
    let edge = bootstrap_with_geo(store, None, 1 << 20, Some(guard), geo)
        .await
        .unwrap();
    edge.routes.install(RouteTable::from_snapshot(snapshot(
        1,
        vec![spa_route("g.test", "e", &key, &[])],
    )));
    edge
}

#[tokio::test]
async fn proxied_requests_carry_the_country() {
    let edge = edge_with(Geo::from_bytes(country_db("SG")).unwrap()).await;
    let g = request(
        &edge,
        "GET",
        "g.test",
        "/api/x",
        &[("x-forwarded-for", "1.2.3.4")],
    )
    .await;
    assert_eq!(g.text(), "SG");
    let forged = request(
        &edge,
        "GET",
        "g.test",
        "/api/x",
        &[("x-forwarded-for", "9.9.9.9"), (COUNTRY_HEADER, "US")],
    )
    .await;
    assert_eq!(forged.text(), "-", "a client's own geo header never passes");
}

#[tokio::test]
async fn no_database_no_geo_header() {
    let edge = edge_with(Geo::none()).await;
    let g = request(
        &edge,
        "GET",
        "g.test",
        "/api/x",
        &[("x-forwarded-for", "1.2.3.4"), (COUNTRY_HEADER, "US")],
    )
    .await;
    assert_eq!(g.text(), "-");
}
