// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The control stream against an in-process ployd-api stand-in: bearer
//! token, Hello first, snapshot, a pointer swap visible on every replica
//! within 1 s, Ack and Traffic up, and reconnecting after the stream drops.

mod common;

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use common::*;
use pb::edge_control_service_server::{EdgeControlService, EdgeControlServiceServer};
use pb::{session_request, session_response};
use ployd_edge::app::bootstrap;
use ployd_edge::control::{self, ControlConfig};
use ployd_edge::serve::Edge;
use ployd_proto::edge::v1 as pb;
use serde_json::json;
use tokio::sync::mpsc;
use tokio_stream::wrappers::{ReceiverStream, TcpListenerStream};
use tonic::{Request, Response, Status, Streaming};

type Out = mpsc::Sender<Result<pb::SessionResponse, Status>>;

#[derive(Default)]
struct Seen {
    hellos: Vec<pb::Hello>,
    acks: Vec<(String, u64)>,
    traffic: Vec<pb::Traffic>,
    rejected: usize,
}

struct Api {
    token: String,
    snapshot: Mutex<pb::RouteSnapshot>,
    streams: Mutex<Vec<Out>>,
    seen: Arc<Mutex<Seen>>,
}

#[tonic::async_trait]
impl EdgeControlService for Api {
    type SessionStream = ReceiverStream<Result<pb::SessionResponse, Status>>;

    async fn session(
        &self,
        req: Request<Streaming<pb::SessionRequest>>,
    ) -> Result<Response<Self::SessionStream>, Status> {
        let auth = req
            .metadata()
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default();
        if auth != format!("Bearer {}", self.token) {
            self.seen.lock().unwrap().rejected += 1;
            return Err(Status::unauthenticated("bad token"));
        }
        let mut inbound = req.into_inner();
        let first = inbound.message().await?.and_then(|m| m.msg);
        let Some(session_request::Msg::Hello(hello)) = first else {
            return Err(Status::invalid_argument("Hello must come first"));
        };
        let replica = hello.replica_id.clone();
        self.seen.lock().unwrap().hellos.push(hello);
        let (tx, rx) = mpsc::channel(16);
        let snap = self.snapshot.lock().unwrap().clone();
        tx.send(Ok(pb::SessionResponse {
            msg: Some(session_response::Msg::Snapshot(snap)),
        }))
        .await
        .unwrap();
        self.streams.lock().unwrap().push(tx);
        let seen = Arc::clone(&self.seen);
        tokio::spawn(async move {
            while let Ok(Some(m)) = inbound.message().await {
                match m.msg {
                    Some(session_request::Msg::Ack(a)) => seen
                        .lock()
                        .unwrap()
                        .acks
                        .push((replica.clone(), a.revision)),
                    Some(session_request::Msg::Traffic(t)) => seen.lock().unwrap().traffic.push(t),
                    _ => {}
                }
            }
        });
        Ok(Response::new(ReceiverStream::new(rx)))
    }
}

impl Api {
    async fn broadcast(&self, msg: session_response::Msg) {
        let streams: Vec<Out> = self.streams.lock().unwrap().clone();
        for s in streams {
            let _ = s
                .send(Ok(pb::SessionResponse {
                    msg: Some(msg.clone()),
                }))
                .await;
        }
    }
}

async fn wait_for(what: &str, limit: Duration, mut f: impl AsyncFnMut() -> bool) -> Duration {
    let start = Instant::now();
    while start.elapsed() < limit {
        if f().await {
            return start.elapsed();
        }
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    panic!("timed out waiting for {what}");
}

async fn body(edge: &Edge) -> String {
    get(edge, "swap.test", "/").await.text()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn stream_swaps_pointer_within_a_second_on_every_replica() {
    let store = store();
    let mut keys = Vec::new();
    for name in ["a", "b"] {
        keys.push(
            release(
                &store,
                &rel(name),
                &files(&[(
                    "/index.html",
                    &format!("<html><head></head>release {name}</html>"),
                )]),
                &BTreeMap::new(),
                json!({}),
            )
            .await,
        );
    }
    let mut snap = snapshot(1, vec![spa_route("swap.test", "env_swap", &keys[0], &[])]);
    snap.settings = Some(pb::EdgeSettings {
        traffic_report_seconds: 1,
        ..Default::default()
    });
    let seen = Arc::new(Mutex::new(Seen::default()));
    let api = Arc::new(Api {
        token: "edge-token-123".into(),
        snapshot: Mutex::new(snap),
        streams: Mutex::new(Vec::new()),
        seen: Arc::clone(&seen),
    });
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    {
        let api = Arc::clone(&api);
        tokio::spawn(async move {
            tonic::transport::Server::builder()
                .add_service(EdgeControlServiceServer::from_arc(api))
                .serve_with_incoming(TcpListenerStream::new(listener))
                .await
                .unwrap();
        });
    }

    // A replica with the wrong token gets nothing.
    let intruder = bootstrap(store.clone(), None, 1 << 20, None).await.unwrap();
    let bad = tokio::spawn(control::run(
        Arc::clone(&intruder),
        ControlConfig {
            url: url.clone(),
            token: "wrong".into(),
            replica_id: "intruder".into(),
        },
    ));

    let mut edges = Vec::new();
    for i in 0..2 {
        let edge = bootstrap(store.clone(), None, 1 << 20, None).await.unwrap();
        tokio::spawn(control::run(
            Arc::clone(&edge),
            ControlConfig {
                url: url.clone(),
                token: "edge-token-123".into(),
                replica_id: format!("edge-{i}"),
            },
        ));
        edges.push(edge);
    }
    for e in &edges {
        wait_for("the first snapshot", Duration::from_secs(5), async || {
            body(e).await.contains("release a")
        })
        .await;
    }
    wait_for(
        "both Acks of revision 1",
        Duration::from_secs(2),
        async || {
            seen.lock()
                .unwrap()
                .acks
                .iter()
                .filter(|(_, r)| *r == 1)
                .count()
                == 2
        },
    )
    .await;
    {
        let s = seen.lock().unwrap();
        let mut ids: Vec<_> = s.hellos.iter().map(|h| h.replica_id.clone()).collect();
        ids.sort();
        assert_eq!(ids, ["edge-0", "edge-1"]);
        assert!(s.hellos.iter().all(|h| !h.version.is_empty()));
        assert!(s.rejected >= 1);
    }
    assert!(!intruder.routes.current().routes.contains_key("swap.test"));
    bad.abort();

    // The pointer swap.
    let sent = Instant::now();
    api.broadcast(session_response::Msg::Update(pb::RouteUpdate {
        revision: 2,
        hostname: "swap.test".into(),
        route: Some(spa_route(
            "swap.test",
            "env_swap",
            &keys[1],
            &[keys[0].clone()],
        )),
        removed: false,
    }))
    .await;
    for e in &edges {
        wait_for("the swap", Duration::from_secs(1), async || {
            body(e).await.contains("release b")
        })
        .await;
    }
    let took = sent.elapsed();
    assert!(took < Duration::from_secs(1), "swap took {took:?}");
    eprintln!("pointer swap visible on both replicas after {took:?}");
    wait_for("Acks of revision 2", Duration::from_secs(1), async || {
        seen.lock()
            .unwrap()
            .acks
            .iter()
            .filter(|(_, r)| *r == 2)
            .count()
            == 2
    })
    .await;

    // Traffic is reported per environment (interval from the snapshot).
    wait_for("a Traffic report", Duration::from_secs(4), async || {
        seen.lock().unwrap().traffic.iter().any(|t| {
            t.environments
                .iter()
                .any(|e| e.environment_id == "env_swap" && e.requests > 0)
        })
    })
    .await;

    // The stream drops (ployd-api restarts); replicas keep serving, then
    // reconnect and take the new snapshot.
    *api.snapshot.lock().unwrap() =
        snapshot(3, vec![spa_route("swap.test", "env_swap", &keys[0], &[])]);
    let hellos_before = seen.lock().unwrap().hellos.len();
    api.streams.lock().unwrap().clear();
    for e in &edges {
        assert!(body(e).await.contains("release b"));
    }
    for e in &edges {
        wait_for("the reconnect", Duration::from_secs(5), async || {
            body(e).await.contains("release a")
        })
        .await;
    }
    let s = seen.lock().unwrap();
    assert!(s.hellos.len() >= hellos_before + 2);
    assert!(
        s.hellos[hellos_before..]
            .iter()
            .all(|h| h.have_revision == 2)
    );
}
