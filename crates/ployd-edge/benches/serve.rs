// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Local latency benchmark for the claim "p99 under 5 ms for cached assets at
//! 5,000 req/s on 1 vCPU". Not part of the merge gate.
//!
//!   cargo bench -p ployd-edge --bench serve
//!   BENCH_RPS=5000 BENCH_SECS=10 BENCH_CONNS=50 cargo bench -p ployd-edge --bench serve
//!
//! The server runs on a single-threaded runtime on its own OS thread (one
//! core's worth of serving); clients run on another runtime and send at a
//! fixed rate (open loop), so a slow server shows up as latency instead of
//! as a lower request rate. Latency is measured from the scheduled send time.

use std::sync::Arc;
use std::time::{Duration, Instant};

use bytes::Bytes;
use http_body_util::{BodyExt, Empty};
use hyper_util::rt::TokioIo;
use object_store::memory::InMemory;
use object_store::path::Path as ObjPath;
use object_store::{ObjectStore, ObjectStoreExt, PutPayload};
use ployd_edge::app::{bootstrap, serve_http};
use ployd_edge::routes::RouteTable;
use ployd_proto::edge::v1 as pb;

fn env(name: &str, default: u64) -> u64 {
    std::env::var(name)
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(default)
}

async fn setup() -> (Arc<dyn ObjectStore>, Vec<String>) {
    let store: Arc<dyn ObjectStore> = Arc::new(InMemory::new());
    let mut files = serde_json::Map::new();
    let mut paths = Vec::new();
    for i in 0..20 {
        let body = format!("/* asset {i} */ {}", "x".repeat(2000 + i * 300));
        let hash = blake3::hash(body.as_bytes()).to_hex().to_string();
        store
            .put(
                &ObjPath::from(format!("blobs/{hash}")),
                PutPayload::from(Bytes::from(body.clone())),
            )
            .await
            .unwrap();
        let path = format!("/assets/chunk-{i}-{}.js", &hash[..8]);
        files.insert(
            path.clone(),
            serde_json::json!({"hash": hash, "size": body.len(), "contentType": "text/javascript"}),
        );
        paths.push(path);
    }
    let m = serde_json::json!({"version": 1, "releaseId": "rel_bench0000000000000000000000",
        "files": files, "routes": [], "headers": [], "redirects": [], "fallback": null});
    store
        .put(
            &ObjPath::from("manifests/rel_bench0000000000000000000000.json"),
            PutPayload::from(serde_json::to_vec(&m).unwrap()),
        )
        .await
        .unwrap();
    (store, paths)
}

fn main() {
    let rps = env("BENCH_RPS", 5000);
    let secs = env("BENCH_SECS", 10);
    let conns = env("BENCH_CONNS", 50);

    let (addr_tx, addr_rx) = std::sync::mpsc::channel();
    let server = std::thread::spawn(move || {
        let rt = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        rt.block_on(async move {
            let (store, paths) = setup().await;
            let edge = bootstrap(store, None, 64 << 20, None).await.unwrap();
            edge.routes
                .install(RouteTable::from_snapshot(pb::RouteSnapshot {
                    revision: 1,
                    routes: vec![pb::Route {
                        hostname: "bench.test".into(),
                        target: Some(pb::route::Target::Spa(pb::SpaTarget {
                            manifest_key: "manifests/rel_bench0000000000000000000000.json".into(),
                            previous_manifest_keys: vec![],
                        })),
                        ..Default::default()
                    }],
                    ..Default::default()
                }));
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            addr_tx
                .send((listener.local_addr().unwrap(), paths))
                .unwrap();
            serve_http(listener, edge, std::future::pending()).await;
        });
    });
    drop(server);
    let (addr, paths) = addr_rx.recv().unwrap();
    let paths = Arc::new(paths);

    let rt = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2)
        .enable_all()
        .build()
        .unwrap();
    let mut lat: Vec<Duration> = rt.block_on(async move {
        // Warm the caches.
        let mut tasks = Vec::new();
        let interval = Duration::from_secs_f64(conns as f64 / rps as f64);
        let start = Instant::now() + Duration::from_millis(200);
        let end = start + Duration::from_secs(secs);
        for c in 0..conns {
            let paths = Arc::clone(&paths);
            tasks.push(tokio::spawn(async move {
                let stream = tokio::net::TcpStream::connect(addr).await.unwrap();
                stream.set_nodelay(true).unwrap();
                let (mut send, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
                    .await
                    .unwrap();
                tokio::spawn(conn);
                let mut out = Vec::new();
                // Spread the connections over one interval.
                let mut next = start + interval.mul_f64(c as f64 / conns as f64);
                let mut i = c as usize;
                while next < end {
                    tokio::time::sleep_until(next.into()).await;
                    let req = http::Request::get(paths[i % paths.len()].as_str())
                        .header("host", "bench.test")
                        .body(Empty::<Bytes>::new())
                        .unwrap();
                    let resp = send.send_request(req).await.unwrap();
                    assert_eq!(resp.status(), 200);
                    let _ = resp.into_body().collect().await.unwrap();
                    out.push(next.elapsed());
                    next += interval;
                    i += 1;
                }
                out
            }));
        }
        let mut all = Vec::new();
        for t in tasks {
            all.extend(t.await.unwrap());
        }
        all
    });
    lat.sort();
    let n = lat.len();
    let pct = |p: f64| lat[((n as f64 * p) as usize).min(n - 1)];
    println!(
        "ployd-edge cached assets: {n} requests at {rps} req/s target over {secs}s, {conns} connections, server on 1 thread"
    );
    println!(
        "  p50 {:?}  p90 {:?}  p99 {:?}  p99.9 {:?}  max {:?}",
        pct(0.50),
        pct(0.90),
        pct(0.99),
        pct(0.999),
        lat[n - 1]
    );
}
