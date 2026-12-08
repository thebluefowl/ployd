// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The connector with a real hyper client and a local server.

use bytes::Bytes;
use http_body_util::{BodyExt, Empty};
use hyper_util::client::legacy::Client;
use hyper_util::rt::TokioExecutor;
use ployd_egress::{DEFAULT_MAX_REDIRECTS, Guard, GuardedConnector, Policy, Reason};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

/// Serves one fixed response to every connection.
async fn serve(response: &'static str) -> String {
    let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = l.local_addr().unwrap();
    tokio::spawn(async move {
        loop {
            let Ok((mut s, _)) = l.accept().await else {
                return;
            };
            tokio::spawn(async move {
                let mut buf = [0u8; 4096];
                let _ = s.read(&mut buf).await;
                let _ = s.write_all(response.as_bytes()).await;
                let _ = s.shutdown().await;
            });
        }
    });
    format!("http://{addr}/")
}

fn client(policy: Policy) -> Client<GuardedConnector, Empty<Bytes>> {
    Client::builder(TokioExecutor::new()).build(GuardedConnector::new(Guard::new(policy)))
}

fn local_allowed() -> Policy {
    Policy {
        allow_hosts: vec!["127.0.0.1".into()],
        ..Policy::default()
    }
}

fn reason_of(e: &hyper_util::client::legacy::Error) -> Option<Reason> {
    let mut src: Option<&(dyn std::error::Error + 'static)> = std::error::Error::source(e);
    while let Some(s) = src {
        if let Some(d) = s.downcast_ref::<ployd_egress::Error>() {
            return d.denied().map(|d| d.reason);
        }
        src = s.source();
    }
    None
}

#[tokio::test]
async fn reaches_allowlisted_server() {
    let url = serve("HTTP/1.1 200 OK\r\ncontent-length: 2\r\nconnection: close\r\n\r\nok").await;
    let resp = client(local_allowed())
        .get(url.parse().unwrap())
        .await
        .unwrap();
    let body = resp.into_body().collect().await.unwrap().to_bytes();
    assert_eq!(&body[..], b"ok");
}

#[tokio::test]
async fn refuses_loopback_without_allowlist() {
    let url = serve("HTTP/1.1 200 OK\r\ncontent-length: 0\r\n\r\n").await;
    let err = client(Policy::default())
        .get(url.parse().unwrap())
        .await
        .unwrap_err();
    assert_eq!(reason_of(&err), Some(Reason::Loopback), "{err:?}");
}

#[tokio::test]
async fn redirect_to_metadata_is_refused() {
    let url = serve(
        "HTTP/1.1 302 Found\r\nlocation: http://169.254.169.254/latest/meta-data/\r\ncontent-length: 0\r\nconnection: close\r\n\r\n",
    )
    .await;
    let c = client(local_allowed());
    let resp = c.get(url.parse().unwrap()).await.unwrap();
    assert_eq!(resp.status(), 302);
    let location = resp.headers()["location"].to_str().unwrap().to_owned();
    // A caller that follows redirects asks first ...
    let guard = Guard::new(local_allowed());
    let err = guard
        .check_redirect(1, DEFAULT_MAX_REDIRECTS, &location)
        .await
        .unwrap_err();
    assert_eq!(err.denied().unwrap().reason, Reason::Metadata);
    // ... and the connector refuses the connection even if it did not.
    let err = c.get(location.parse().unwrap()).await.unwrap_err();
    assert_eq!(reason_of(&err), Some(Reason::Metadata), "{err:?}");
}
