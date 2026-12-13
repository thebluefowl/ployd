// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Env injection, version skew, proxy rewrites through the outbound guard,
//! `/__ployd/*`, preview protection, and the cold start without ployd-api.

mod common;

use std::collections::BTreeMap;
use std::convert::Infallible;
use std::io;
use std::net::{IpAddr, SocketAddr};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use bytes::Bytes;
use common::*;
use http::{Request, Response};
use http_body_util::Full;
use hyper::body::Incoming;
use hyper::service::service_fn;
use hyper_util::rt::{TokioExecutor, TokioIo};
use ployd_edge::app::bootstrap;
use ployd_edge::routes::RouteTable;
use ployd_egress::{Cidr, Guard, Policy, Resolver};
use ployd_proto::edge::v1 as pb;
use serde_json::{Value, json};

#[tokio::test]
async fn public_env_is_served_and_injected_only_when_set() {
    let store = store();
    let html = "<!doctype html><html><head><title>t</title></head><body>x</body></html>";
    let mut encs = BTreeMap::new();
    encs.insert(
        "/index.html".to_owned(),
        [("br".to_owned(), "BR".to_owned())].into_iter().collect(),
    );
    let key = release(
        &store,
        &rel("env"),
        &files(&[("/index.html", html)]),
        &encs,
        json!({"publicEnv": {"API_URL": "https://api.example.com", "FLAG": "</script>"}}),
    )
    .await;
    let empty_env = release(
        &store,
        &rel("noenv"),
        &files(&[("/index.html", html)]),
        &BTreeMap::new(),
        json!({"publicEnv": {}}),
    )
    .await;
    let edge = bootstrap(store, None, 1 << 20, None).await.unwrap();
    edge.routes.install(RouteTable::from_snapshot(snapshot(
        1,
        vec![
            spa_route("env.test", "e1", &key, &[]),
            spa_route("noenv.test", "e2", &empty_env, &[]),
        ],
    )));

    let js = get(&edge, "env.test", "/__ployd/env.js").await;
    assert_eq!(js.status, 200);
    assert_eq!(
        js.header("content-type"),
        Some("text/javascript; charset=utf-8")
    );
    assert_eq!(js.header("cache-control"), Some("no-cache"));
    assert!(
        js.text()
            .contains("\"API_URL\":\"https://api.example.com\"")
    );
    assert!(!js.text().contains("</script>"));
    let etag = js.header("etag").unwrap().to_owned();
    let again = request(
        &edge,
        "GET",
        "env.test",
        "/__ployd/env.js",
        &[("if-none-match", &etag)],
    )
    .await;
    assert_eq!(again.status, 304);

    // The HTML gets the script tag in <head>, a different ETag, and no
    // precompressed variant (its bytes changed).
    let page = request(
        &edge,
        "GET",
        "env.test",
        "/deep/link",
        &[("accept-encoding", "br")],
    )
    .await;
    assert_eq!(page.status, 200);
    assert!(
        page.text()
            .contains("<head><script src=\"/__ployd/env.js\"></script><title>"),
        "{}",
        page.text()
    );
    assert!(page.header("content-encoding").is_none());
    let plain_etag = format!("\"{}\"", blake3::hash(html.as_bytes()).to_hex());
    assert_ne!(page.header("etag"), Some(plain_etag.as_str()));
    assert_eq!(
        page.header("content-length").unwrap(),
        page.body.len().to_string()
    );

    // An empty publicEnv is off (D12: opt-in).
    assert_eq!(
        get(&edge, "noenv.test", "/__ployd/env.js").await.status,
        404
    );
    let p = request(
        &edge,
        "GET",
        "noenv.test",
        "/",
        &[("accept-encoding", "br")],
    )
    .await;
    assert_eq!(p.text(), html);
}

#[tokio::test]
async fn hashed_assets_of_previous_releases_still_200() {
    let store = store();
    let mut keys = Vec::new();
    for i in 0..5 {
        let asset = format!("/assets/chunk-{i}.js");
        let body = format!("chunk {i}");
        let k = release(
            &store,
            &rel(&format!("r{i}")),
            &files(&[
                (
                    "/index.html",
                    &format!("<html><head></head>release {i}</html>"),
                ),
                (&asset, &body),
                (&format!("/only-{i}.html"), "old page"),
                (&format!("/gone-{i}.txt"), "deleted later"),
            ]),
            &BTreeMap::new(),
            json!({}),
        )
        .await;
        keys.push(k);
    }
    let edge = bootstrap(store, None, 1 << 20, None).await.unwrap();
    edge.routes.install(RouteTable::from_snapshot(snapshot(
        1,
        vec![spa_route("app.test", "e", &keys[0], &[])],
    )));
    assert_eq!(
        get(&edge, "app.test", "/assets/chunk-0.js").await.status,
        200
    );

    // Deploy release 4; releases 3, 2, 1 are the previous three.
    edge.routes.update(pb::RouteUpdate {
        revision: 2,
        hostname: "app.test".into(),
        route: Some(spa_route(
            "app.test",
            "e",
            &keys[4],
            &[keys[3].clone(), keys[2].clone(), keys[1].clone()],
        )),
        removed: false,
    });
    assert!(
        get(&edge, "app.test", "/")
            .await
            .text()
            .contains("release 4")
    );
    for i in 1..=4 {
        let g = get(&edge, "app.test", &format!("/assets/chunk-{i}.js")).await;
        assert_eq!(g.status, 200, "chunk {i}");
        assert_eq!(g.text(), format!("chunk {i}"));
        assert_eq!(
            g.header("cache-control"),
            Some("public, max-age=31536000, immutable")
        );
    }
    // Older than three releases back: gone.
    assert_eq!(
        get(&edge, "app.test", "/assets/chunk-0.js").await.status,
        404
    );
    // HTML of an old release is never served from it.
    assert_eq!(get(&edge, "app.test", "/only-3.html").await.status, 404);
    // Nor are removed files that are not content-hashed.
    assert_eq!(get(&edge, "app.test", "/gone-3.txt").await.status, 404);
}

/// An upstream that records what reached it.
async fn upstream() -> (SocketAddr, Arc<Mutex<Vec<(String, String)>>>) {
    let seen = Arc::new(Mutex::new(Vec::new()));
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let s = Arc::clone(&seen);
    tokio::spawn(async move {
        loop {
            let (stream, _) = listener.accept().await.unwrap();
            let s = Arc::clone(&s);
            let svc = service_fn(move |req: Request<Incoming>| {
                let s = Arc::clone(&s);
                async move {
                    let pq = req.uri().path_and_query().unwrap().to_string();
                    let cookie = req
                        .headers()
                        .get("cookie")
                        .map(|v| v.to_str().unwrap().to_owned())
                        .unwrap_or_default();
                    s.lock().unwrap().push((pq.clone(), cookie));
                    Ok::<_, Infallible>(Response::new(Full::new(Bytes::from(format!(
                        "upstream saw {pq}"
                    )))))
                }
            });
            tokio::spawn(async move {
                let _ = hyper_util::server::conn::auto::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });
    (addr, seen)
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

#[tokio::test]
async fn proxy_rewrites_and_ployd_paths_are_never_forwarded() {
    let (addr, seen) = upstream().await;
    let store = store();
    let key = release(
        &store,
        &rel("proxy"),
        &files(&[("/index.html", "<html><head></head></html>")]),
        &BTreeMap::new(),
        json!({"routes": [
            {"source": "/api/*", "destination": format!("http://upstream.test:{}/v1/:splat", addr.port())},
            {"source": "/*", "destination": format!("http://upstream.test:{}/all/:splat", addr.port())}
        ]}),
    )
    .await;
    // The upstream is loopback; only the allowlist lets the test reach it,
    // the same exception a same-team Service gets.
    let dns = FakeDns([("upstream.test".to_owned(), vec![addr.ip()])].into());
    let guard = Guard::with_resolver(
        Policy {
            allow_hosts: vec!["upstream.test".into()],
            ..Default::default()
        },
        Arc::new(dns),
    );
    let edge = bootstrap(store, None, 1 << 20, Some(guard)).await.unwrap();
    edge.routes.install(RouteTable::from_snapshot(snapshot(
        1,
        vec![spa_route("p.test", "e", &key, &[])],
    )));

    let g = request(
        &edge,
        "POST",
        "p.test",
        "/api/users/7?x=1",
        &[("cookie", "a=1; __ployd_access=secret; b=2")],
    )
    .await;
    assert_eq!(g.status, 200, "{}", g.text());
    assert_eq!(g.text(), "upstream saw /v1/users/7?x=1");
    {
        let s = seen.lock().unwrap();
        assert_eq!(s.len(), 1);
        assert_eq!(
            s[0].1, "a=1; b=2",
            "the access cookie must not leave the edge"
        );
    }

    // A catch-all rewrite still never sees /__ployd/*.
    for p in [
        "/__ployd/env.js",
        "/__ployd/anything",
        "/__ployd/auth",
        "/__ployd",
    ] {
        let g = get(&edge, "p.test", p).await;
        assert!(g.status == 404 || g.status == 403, "{p}: {}", g.status);
    }
    assert_eq!(
        seen.lock().unwrap().len(),
        1,
        "nothing under /__ployd/ was forwarded"
    );
    assert_eq!(
        get(&edge, "p.test", "/other").await.text(),
        "upstream saw /all/other"
    );
}

const EGRESS_CASES: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../internal/egress/testdata/cases.json"
));

/// Every address the shared outbound-guard table refuses is refused as a
/// proxy rewrite target too, before any connection is made.
#[tokio::test]
async fn rewrite_to_refused_address_is_refused() {
    let table: Value = serde_json::from_str(EGRESS_CASES).unwrap();
    let strs = |v: &Value| -> Vec<String> {
        v.as_array()
            .map(|a| a.iter().map(|s| s.as_str().unwrap().to_owned()).collect())
            .unwrap_or_default()
    };
    let mut checked = 0;
    let mut failures = Vec::new();
    for c in table["cases"].as_array().unwrap() {
        if c["kind"] != "host" || c["expect"] != "deny" {
            continue;
        }
        let host = c["host"].as_str().unwrap();
        let dns: BTreeMap<String, Vec<IpAddr>> = c["dns"]
            .as_object()
            .map(|m| {
                m.iter()
                    .map(|(k, v)| {
                        (
                            k.clone(),
                            strs(v).iter().map(|s| s.parse().unwrap()).collect(),
                        )
                    })
                    .collect()
            })
            .unwrap_or_default();
        let cidrs =
            |v: &Value| -> Vec<Cidr> { strs(v).iter().map(|s| s.parse().unwrap()).collect() };
        let p = &c["policy"];
        let guard = Guard::with_resolver(
            Policy {
                cluster_cidrs: cidrs(&p["cluster_cidrs"]),
                deny_cidrs: cidrs(&p["deny_cidrs"]),
                allow_hosts: strs(&p["allow_hosts"]),
                allow_host: None,
            },
            Arc::new(FakeDns(dns)),
        );
        let url_host = if host.contains(':') && !host.starts_with('[') {
            format!("[{host}]")
        } else {
            host.to_owned()
        };
        let store = store();
        let key = release(
            &store,
            &rel("egress"),
            &files(&[("/index.html", "x")]),
            &BTreeMap::new(),
            json!({"routes": [{"source": "/p/*", "destination": format!("http://{url_host}/:splat")}]}),
        )
        .await;
        let edge = bootstrap(store, None, 1 << 20, Some(guard)).await.unwrap();
        edge.routes.install(RouteTable::from_snapshot(snapshot(
            1,
            vec![spa_route("e.test", "e", &key, &[])],
        )));
        let g = tokio::time::timeout(Duration::from_secs(5), get(&edge, "e.test", "/p/x"))
            .await
            .expect("a refusal must not wait on a connection");
        checked += 1;
        if g.status != 502 || g.header("x-ployd-error") != Some("egress-refused") {
            failures.push(format!(
                "{}: {} {:?} {}",
                c["name"],
                g.status,
                g.header("x-ployd-error"),
                g.text()
            ));
        }
    }
    assert!(checked >= 50, "only {checked} cases");
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[tokio::test]
async fn protected_preview_needs_a_signed_token() {
    use base64::Engine;
    use base64::engine::general_purpose::URL_SAFE_NO_PAD;
    use ed25519_dalek::{Signer, SigningKey};

    let sk = SigningKey::from_bytes(&[7; 32]);
    let sign = |host: &str, exp: i64| {
        let p = json!({"h": host, "exp": exp, "t": "team_1"}).to_string();
        let head = format!("v1.k1.{}", URL_SAFE_NO_PAD.encode(p));
        let sig = sk.sign(head.as_bytes());
        format!("{head}.{}", URL_SAFE_NO_PAD.encode(sig.to_bytes()))
    };
    let store = store();
    let key = release(
        &store,
        &rel("prev"),
        &files(&[
            ("/index.html", "<html><head></head>preview</html>"),
            ("/assets/a-1.js", "a"),
        ]),
        &BTreeMap::new(),
        json!({}),
    )
    .await;
    let edge = bootstrap(store, None, 1 << 20, None).await.unwrap();
    let mut route = spa_route("prev.test", "e", &key, &[]);
    route.kind = pb::EnvironmentKind::Preview as i32;
    route.protection = Some(pb::Protection {
        enabled: true,
        team_id: "team_1".into(),
    });
    let mut snap = snapshot(1, vec![route, spa_route("prod.test", "e2", &key, &[])]);
    snap.access_keys = vec![pb::AccessKey {
        key_id: "k1".into(),
        public_key: sk.verifying_key().to_bytes().to_vec(),
        not_after: None,
    }];
    snap.settings = Some(pb::EdgeSettings {
        auth_url: "https://ployd.example/api/v1/edge/auth".into(),
        ..Default::default()
    });
    edge.routes.install(RouteTable::from_snapshot(snap));

    // Production is unprotected by default.
    assert_eq!(get(&edge, "prod.test", "/").await.status, 200);

    // No cookie: sent to sign in, with the way back.
    let g = get(&edge, "prev.test", "/a/b?c=1").await;
    assert_eq!(g.status, 302);
    assert_eq!(
        g.header("location"),
        Some("https://ployd.example/api/v1/edge/auth?host=prev.test&return=/a/b%3Fc%3D1")
    );
    assert_eq!(get(&edge, "prev.test", "/__ployd/env.js").await.status, 302);

    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs() as i64;
    // A share link (or the sign-in redirect) sets the cookie.
    let tok = sign("prev.test", now + 600);
    let g = get(
        &edge,
        "prev.test",
        &format!("/__ployd/auth?token={tok}&return=/a/b"),
    )
    .await;
    assert_eq!(g.status, 302);
    assert_eq!(g.header("location"), Some("/a/b"));
    let set = g.header("set-cookie").unwrap();
    assert!(set.starts_with(&format!("__ployd_access={tok};")), "{set}");
    assert!(set.contains("HttpOnly") && set.contains("Secure"));

    // An open redirect is not possible.
    let g = get(
        &edge,
        "prev.test",
        &format!("/__ployd/auth?token={tok}&return=//evil.example"),
    )
    .await;
    assert_eq!(g.header("location"), Some("/"));

    let cookie = format!("__ployd_access={tok}");
    let g = request(&edge, "GET", "prev.test", "/a/b", &[("cookie", &cookie)]).await;
    assert_eq!(g.status, 200);
    assert!(g.text().contains("preview"));
    // Shared caches must not keep a protected answer.
    let a = request(
        &edge,
        "GET",
        "prev.test",
        "/assets/a-1.js",
        &[("cookie", &cookie)],
    )
    .await;
    assert_eq!(
        a.header("cache-control"),
        Some("private, max-age=31536000, immutable")
    );

    // Wrong host, expired or forged tokens do not pass.
    for bad in [
        sign("other.test", now + 600),
        sign("prev.test", now - 1),
        format!("{}x", &tok[..tok.len() - 2]),
    ] {
        let c = format!("__ployd_access={bad}");
        assert_eq!(
            request(&edge, "GET", "prev.test", "/", &[("cookie", &c)])
                .await
                .status,
            302
        );
        let g = get(&edge, "prev.test", &format!("/__ployd/auth?token={bad}")).await;
        assert_eq!(g.status, 403);
    }
}

#[tokio::test]
async fn serves_after_restart_with_control_plane_down() {
    let dir = tempfile::tempdir().unwrap();
    let store = store();
    let key = release(
        &store,
        &rel("lkg"),
        &files(&[
            ("/index.html", "<html><head></head>last known good</html>"),
            ("/assets/x-1.js", "x"),
        ]),
        &BTreeMap::new(),
        json!({}),
    )
    .await;
    {
        // A replica that got its map over the stream (no routes/current.json
        // in storage) and served once.
        let edge = bootstrap(store.clone(), Some(dir.path().into()), 1 << 20, None)
            .await
            .unwrap();
        ployd_edge::control::apply(
            &edge,
            pb::SessionResponse {
                msg: Some(pb::session_response::Msg::Snapshot(snapshot(
                    9,
                    vec![spa_route("lkg.test", "e", &key, &[])],
                ))),
            },
        );
        assert_eq!(get(&edge, "lkg.test", "/").await.status, 200);
        assert_eq!(get(&edge, "lkg.test", "/assets/x-1.js").await.status, 200);
        for _ in 0..100 {
            if dir.path().join("routes.pb").exists()
                && std::fs::read_dir(dir.path().join("cache/blobs"))
                    .unwrap()
                    .count()
                    >= 2
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    }
    // Restart: ployd-api is down (nothing connects), routes/current.json
    // does not exist.
    let edge = bootstrap(store.clone(), Some(dir.path().into()), 1 << 20, None)
        .await
        .unwrap();
    assert!(edge.routes.is_loaded());
    assert_eq!(edge.routes.current().revision, 9);
    let g = get(&edge, "lkg.test", "/some/route").await;
    assert_eq!(g.status, 200);
    assert!(g.text().contains("last known good"));

    // Even object storage gone: the disk cache has the manifest and blobs.
    let edge = bootstrap(common::store(), Some(dir.path().into()), 1 << 20, None)
        .await
        .unwrap();
    assert!(
        get(&edge, "lkg.test", "/")
            .await
            .text()
            .contains("last known good")
    );
    assert_eq!(get(&edge, "lkg.test", "/assets/x-1.js").await.text(), "x");
}

#[tokio::test]
async fn cold_start_reads_routes_current_json() {
    let store = store();
    let key = release(
        &store,
        &rel("cold"),
        &files(&[("/index.html", "<html><head></head>from storage</html>")]),
        &BTreeMap::new(),
        json!({}),
    )
    .await;
    let doc = json!({
        "revision": "12",
        "generatedAt": "2026-12-08T10:00:00Z",
        "routes": [{
            "hostname": "cold.test", "teamId": "t", "projectId": "p", "environmentId": "e",
            "kind": "ENVIRONMENT_KIND_PRODUCTION", "releaseId": rel("cold"),
            "spa": {"manifestKey": key}
        }]
    });
    put(
        &store,
        "routes/current.json",
        serde_json::to_vec(&doc).unwrap(),
    )
    .await;
    let dir = tempfile::tempdir().unwrap();
    let edge = bootstrap(store, Some(dir.path().into()), 1 << 20, None)
        .await
        .unwrap();
    assert!(edge.routes.is_loaded());
    assert_eq!(edge.routes.current().revision, 12);
    assert!(
        get(&edge, "cold.test", "/")
            .await
            .text()
            .contains("from storage")
    );
}

#[tokio::test]
async fn not_ready_until_a_map_is_loaded() {
    // Storage unreachable and nothing on disk: not ready.
    let s3 = object_store::aws::AmazonS3Builder::new()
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
    let edge = bootstrap(Arc::new(s3), None, 1 << 20, None).await.unwrap();
    assert!(!edge.routes.is_loaded());
    // A fresh install (no routes/current.json) is ready with an empty map.
    let edge = bootstrap(store(), None, 1 << 20, None).await.unwrap();
    assert!(edge.routes.is_loaded());
}
