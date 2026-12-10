// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! WP-15: a server app's static mounts (Next.js `_next/static` and
//! `public/` files) are served from the release's manifest; any other path
//! of that hostname is the app's, never the edge's.

mod common;

use std::collections::BTreeMap;

use common::*;
use ployd_edge::app::bootstrap;
use ployd_edge::routes::RouteTable;
use ployd_proto::edge::v1 as pb;
use serde_json::json;

fn server_route(host: &str, key: &str, files: &[&str]) -> pb::Route {
    let mut mounts = vec![pb::StaticMount {
        path_prefix: "/_next/static/".into(),
        manifest_key: key.into(),
    }];
    for f in files {
        mounts.push(pb::StaticMount {
            path_prefix: (*f).into(),
            manifest_key: key.into(),
        });
    }
    pb::Route {
        hostname: host.into(),
        team_id: "team_x".into(),
        project_id: "prj_x".into(),
        environment_id: "env_srv".into(),
        kind: pb::EnvironmentKind::Production as i32,
        release_id: "rel_srv".into(),
        target: Some(pb::route::Target::Server(pb::ServerTarget {
            service_host: "env-srv.ployd-t-acme.svc.cluster.local".into(),
            service_port: 80,
            state: pb::ServerState::Running as i32,
            static_mounts: mounts,
            route_timeout_seconds: 120,
        })),
        protection: None,
        rate_limit_rps: 0,
    }
}

#[tokio::test]
async fn server_static_mounts_are_served_from_the_manifest() {
    let store = store();
    let key = release(
        &store,
        &rel("next"),
        &files(&[
            (
                "/_next/static/abc/_buildManifest.js",
                "self.__BUILD_MANIFEST={}",
            ),
            ("/_next/static/chunks/app/page-1.js", "chunk"),
            ("/robots.txt", "User-agent: *"),
            ("/index.html", "<html>not served for a server app</html>"),
        ]),
        &BTreeMap::new(),
        json!({"fallback": null, "headers": [{"source": "/_next/static/*",
            "headers": {"Cache-Control": "public, max-age=31536000, immutable"}}]}),
    )
    .await;
    let edge = bootstrap(store, None, 1 << 20, None).await.unwrap();
    edge.routes.install(RouteTable::from_snapshot(snapshot(
        1,
        vec![server_route("web.test", &key, &["/robots.txt"])],
    )));

    let chunk = get(&edge, "web.test", "/_next/static/chunks/app/page-1.js").await;
    assert_eq!(chunk.status, 200);
    assert_eq!(chunk.text(), "chunk");
    assert_eq!(
        chunk.header("cache-control"),
        Some("public, max-age=31536000, immutable")
    );
    let robots = get(&edge, "web.test", "/robots.txt").await;
    assert_eq!(robots.status, 200);
    assert_eq!(robots.text(), "User-agent: *");

    // A missing asset is a 404, never an SPA fallback.
    assert_eq!(
        get(&edge, "web.test", "/_next/static/chunks/gone.js")
            .await
            .status,
        404
    );
    // Paths outside the mounts are the app's: the edge serves none of them,
    // not even a file the manifest holds.
    for p in [
        "/",
        "/index.html",
        "/api/health",
        "/robots.txt/x",
        "/_next/data/x.json",
    ] {
        let g = get(&edge, "web.test", p).await;
        assert_eq!(g.status, 404, "{p}");
        assert!(!g.text().contains("not served for a server app"), "{p}");
    }
    let post = request(
        &edge,
        "POST",
        "web.test",
        "/_next/static/chunks/app/page-1.js",
        &[],
    )
    .await;
    assert_eq!(post.status, 405);
}
