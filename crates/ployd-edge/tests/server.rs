// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Over real sockets: the HTTP listener, and /healthz, /readyz, /metrics.

mod common;

use std::collections::BTreeMap;
use std::sync::Arc;

use bytes::Bytes;
use common::*;
use http_body_util::{BodyExt, Empty};
use hyper_util::rt::TokioIo;
use ployd_edge::app::{bootstrap, serve_admin, serve_http};
use ployd_edge::routes::RouteTable;
use serde_json::json;

async fn fetch(addr: std::net::SocketAddr, host: &str, path: &str) -> (u16, String) {
    let stream = tokio::net::TcpStream::connect(addr).await.unwrap();
    let (mut send, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
        .await
        .unwrap();
    tokio::spawn(conn);
    let req = http::Request::get(path)
        .header("host", host)
        .body(Empty::<Bytes>::new())
        .unwrap();
    let resp = send.send_request(req).await.unwrap();
    let status = resp.status().as_u16();
    let body = resp.into_body().collect().await.unwrap().to_bytes();
    (status, String::from_utf8_lossy(&body).into_owned())
}

#[tokio::test]
async fn listeners() {
    let store = store();
    let key = release(
        &store,
        &rel("tcp"),
        &files(&[("/index.html", "<html><head></head>over tcp</html>")]),
        &BTreeMap::new(),
        json!({}),
    )
    .await;
    let unreachable = object_store::aws::AmazonS3Builder::new()
        .with_bucket_name("b")
        .with_region("us-east-1")
        .with_endpoint("http://127.0.0.1:9")
        .with_allow_http(true)
        .with_access_key_id("x")
        .with_secret_access_key("y")
        .with_retry(object_store::RetryConfig {
            max_retries: 0,
            ..Default::default()
        })
        .build()
        .unwrap();
    let cold = bootstrap(Arc::new(unreachable), None, 1 << 20, None)
        .await
        .unwrap();
    let admin = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let admin_addr = admin.local_addr().unwrap();
    tokio::spawn(serve_admin(admin, Arc::clone(&cold)));
    assert_eq!(fetch(admin_addr, "x", "/healthz").await.0, 200);
    assert_eq!(fetch(admin_addr, "x", "/readyz").await.0, 503);
    cold.routes.install(RouteTable::default());
    assert_eq!(fetch(admin_addr, "x", "/readyz").await.0, 200);

    let edge = bootstrap(store, None, 1 << 20, None).await.unwrap();
    edge.routes.install(RouteTable::from_snapshot(snapshot(
        1,
        vec![spa_route("tcp.test", "e", &key, &[])],
    )));
    let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = l.local_addr().unwrap();
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let server = tokio::spawn(serve_http(l, Arc::clone(&edge), async {
        let _ = stopped.await;
    }));
    let (s, b) = fetch(addr, "tcp.test", "/x/y").await;
    assert_eq!(s, 200);
    assert!(b.contains("over tcp"));
    let admin = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let admin_addr = admin.local_addr().unwrap();
    tokio::spawn(serve_admin(admin, Arc::clone(&edge)));
    let (s, m) = fetch(admin_addr, "x", "/metrics").await;
    assert_eq!(s, 200);
    assert!(
        m.contains("ployd_edge_responses_total{code=\"2xx\"} 1"),
        "{m}"
    );
    assert!(m.contains("ployd_edge_route_revision 1"));
    assert!(m.contains("ployd_edge_blob_reads_total{source=\"store\"} 1"));
    stop.send(()).unwrap();
    server.await.unwrap();
}
