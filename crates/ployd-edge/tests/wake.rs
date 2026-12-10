// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! WP-14: the edge as the wake proxy of server-app previews, against an
//! in-process ployd-api stand-in and a local "preview" HTTP server:
//! single-flight Wake (100 concurrent first requests, one Wake), the
//! bounded hold queue, the wake timeout (504), the queued page (503 +
//! Retry-After), a failed wake, the access check on proxied previews, and
//! Traffic reports with in-flight counts.

mod common;

use std::convert::Infallible;
use std::net::SocketAddr;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use bytes::Bytes;
use common::*;
use http::{Request, Response};
use http_body_util::Full;
use hyper::body::Incoming;
use hyper::service::service_fn;
use hyper_util::rt::{TokioExecutor, TokioIo};
use pb::edge_control_service_server::{EdgeControlService, EdgeControlServiceServer};
use pb::{session_request, session_response};
use ployd_edge::app::bootstrap;
use ployd_edge::control::{self, ControlConfig};
use ployd_edge::serve::Edge;
use ployd_proto::edge::v1 as pb;
use tokio::net::TcpListener;
use tokio::sync::mpsc;
use tokio_stream::wrappers::{ReceiverStream, TcpListenerStream};
use tonic::{Status, Streaming};

const TOKEN: &str = "edge-token-wake";
const HOST: &str = "shop-pr-1.preview.test";
const ENV: &str = "env_wake";

/// What the stand-in answers to a Wake.
#[derive(Clone)]
enum OnWake {
    /// WAKING, then the preview starts listening after the delay.
    Start(Duration),
    Queued(u32),
    Failed(&'static str),
    /// WAKING and nothing else.
    Stall,
}

struct Api {
    snapshot: Mutex<pb::RouteSnapshot>,
    on_wake: OnWake,
    /// Where the preview listens once started.
    app: SocketAddr,
    wakes: AtomicUsize,
    traffic: Mutex<Vec<pb::Traffic>>,
}

struct Svc(Arc<Api>);

#[tonic::async_trait]
impl EdgeControlService for Svc {
    type SessionStream = ReceiverStream<Result<pb::SessionResponse, Status>>;

    async fn session(
        &self,
        req: tonic::Request<Streaming<pb::SessionRequest>>,
    ) -> Result<tonic::Response<Self::SessionStream>, Status> {
        let ok = req
            .metadata()
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            == Some(&format!("Bearer {TOKEN}"));
        if !ok {
            return Err(Status::unauthenticated("bad token"));
        }
        let mut inbound = req.into_inner();
        let (tx, rx) = mpsc::channel(64);
        let snap = self.0.snapshot.lock().unwrap().clone();
        tx.send(Ok(pb::SessionResponse {
            msg: Some(session_response::Msg::Snapshot(snap)),
        }))
        .await
        .unwrap();
        let api = Arc::clone(&self.0);
        tokio::spawn(async move {
            while let Ok(Some(m)) = inbound.message().await {
                match m.msg {
                    Some(session_request::Msg::Wake(w)) => {
                        api.wakes.fetch_add(1, Ordering::SeqCst);
                        api.answer(&tx, w).await;
                    }
                    Some(session_request::Msg::Traffic(t)) => api.traffic.lock().unwrap().push(t),
                    _ => {}
                }
            }
        });
        Ok(tonic::Response::new(ReceiverStream::new(rx)))
    }
}

type Out = mpsc::Sender<Result<pb::SessionResponse, Status>>;

impl Api {
    async fn answer(&self, tx: &Out, w: pb::Wake) {
        let (outcome, pos, msg) = match &self.on_wake {
            OnWake::Start(_) | OnWake::Stall => (pb::WakeOutcome::Waking, 0, ""),
            OnWake::Queued(p) => (pb::WakeOutcome::Queued, *p, ""),
            OnWake::Failed(m) => (pb::WakeOutcome::Failed, 0, *m),
        };
        let _ = tx
            .send(Ok(pb::SessionResponse {
                msg: Some(session_response::Msg::WakeResult(pb::WakeResult {
                    request_id: w.request_id,
                    environment_id: w.environment_id,
                    outcome: outcome as i32,
                    queue_position: pos,
                    message: msg.into(),
                })),
            }))
            .await;
        if let OnWake::Start(delay) = self.on_wake {
            let app = self.app;
            tokio::spawn(async move {
                tokio::time::sleep(delay).await;
                // Already listening (a repeated Wake) is fine.
                if let Ok(l) = TcpListener::bind(app).await {
                    serve_app(l);
                }
            });
        }
    }
}

/// The "preview": answers `app <path>`; `/slow` takes 1.5 s.
fn serve_app(listener: TcpListener) {
    tokio::spawn(async move {
        loop {
            let Ok((s, _)) = listener.accept().await else {
                continue;
            };
            let svc = service_fn(|req: Request<Incoming>| async move {
                if req.uri().path() == "/slow" {
                    tokio::time::sleep(Duration::from_millis(1500)).await;
                }
                let cookie = req
                    .headers()
                    .get("cookie")
                    .and_then(|v| v.to_str().ok())
                    .unwrap_or("")
                    .to_owned();
                let host = req
                    .headers()
                    .get("host")
                    .and_then(|v| v.to_str().ok())
                    .unwrap_or("")
                    .to_owned();
                Ok::<_, Infallible>(Response::new(Full::new(Bytes::from(format!(
                    "app {} host={host} cookie={cookie}",
                    req.uri().path()
                )))))
            });
            tokio::spawn(async move {
                let _ = hyper_util::server::conn::auto::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(s), svc)
                    .await;
            });
        }
    });
}

fn preview_route(addr: SocketAddr, state: pb::ServerState) -> pb::Route {
    pb::Route {
        hostname: HOST.into(),
        team_id: "team_1".into(),
        project_id: "prj_1".into(),
        environment_id: ENV.into(),
        kind: pb::EnvironmentKind::Preview as i32,
        release_id: "rel_1".into(),
        target: Some(pb::route::Target::Server(pb::ServerTarget {
            service_host: addr.ip().to_string(),
            service_port: u32::from(addr.port()),
            state: state as i32,
            static_mounts: vec![],
            route_timeout_seconds: 10,
        })),
        protection: None,
        rate_limit_rps: 0,
    }
}

struct Setup {
    edge: Arc<Edge>,
    api: Arc<Api>,
}

/// An edge connected to the stand-in, with the preview at `app` (not
/// listening yet unless `listening`).
async fn setup(
    on_wake: OnWake,
    state: pb::ServerState,
    listening: bool,
    settings: pb::EdgeSettings,
    tweak: impl FnOnce(&mut pb::RouteSnapshot),
) -> Setup {
    // A sleeping preview has no socket at all: the address is freed and
    // taken again when it starts, so the probe is refused until then.
    let app_l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let app = app_l.local_addr().unwrap();
    if listening {
        app_l.set_nonblocking(true).unwrap();
        serve_app(TcpListener::from_std(app_l).unwrap());
    } else {
        drop(app_l);
    }
    let mut snap = snapshot(1, vec![preview_route(app, state)]);
    snap.settings = Some(settings);
    tweak(&mut snap);
    let api = Arc::new(Api {
        snapshot: Mutex::new(snap),
        on_wake,
        app,
        wakes: AtomicUsize::new(0),
        traffic: Mutex::new(Vec::new()),
    });
    let grpc = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", grpc.local_addr().unwrap());
    {
        let api = Arc::clone(&api);
        tokio::spawn(async move {
            tonic::transport::Server::builder()
                .add_service(EdgeControlServiceServer::new(Svc(api)))
                .serve_with_incoming(TcpListenerStream::new(grpc))
                .await
                .unwrap();
        });
    }
    let edge = bootstrap(store(), None, 1 << 20, None).await.unwrap();
    tokio::spawn(control::run(
        Arc::clone(&edge),
        ControlConfig {
            url,
            token: TOKEN.into(),
            replica_id: "edge-wake".into(),
        },
    ));
    let start = Instant::now();
    while !edge.routes.current().routes.contains_key(HOST) {
        assert!(start.elapsed() < Duration::from_secs(5), "no snapshot");
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    // The waker gets the stream's sender right after the snapshot.
    tokio::time::sleep(Duration::from_millis(50)).await;
    Setup { edge, api }
}

fn settings(wake_timeout: u32, report: u32) -> pb::EdgeSettings {
    pb::EdgeSettings {
        wake_timeout_seconds: wake_timeout,
        traffic_report_seconds: report,
        ..Default::default()
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn hundred_first_requests_send_exactly_one_wake() {
    let s = setup(
        OnWake::Start(Duration::from_millis(400)),
        pb::ServerState::Sleeping,
        false,
        settings(30, 10),
        |_| {},
    )
    .await;
    let started = Instant::now();
    let mut tasks = Vec::new();
    for i in 0..100 {
        let edge = Arc::clone(&s.edge);
        tasks.push(tokio::spawn(async move {
            let t = Instant::now();
            let got = get(&edge, HOST, &format!("/p{i}")).await;
            (got.status, got.text(), t.elapsed())
        }));
    }
    let mut slowest = Duration::ZERO;
    for (i, t) in tasks.into_iter().enumerate() {
        let (status, body, took) = t.await.unwrap();
        assert_eq!(status, 200, "request {i}: {body}");
        assert!(
            body.starts_with(&format!("app /p{i} host={HOST}")),
            "{body}"
        );
        slowest = slowest.max(took);
    }
    eprintln!(
        "100 held requests answered; slowest {slowest:?} (preview started 400 ms after the Wake)"
    );
    assert!(slowest < Duration::from_secs(5), "slowest {slowest:?}");
    assert!(started.elapsed() >= Duration::from_millis(400));
    // Exactly one Wake reached ployd-api, and the edge counted one.
    tokio::time::sleep(Duration::from_millis(200)).await;
    assert_eq!(s.api.wakes.load(Ordering::SeqCst), 1);
    assert!(
        s.edge
            .metrics
            .render()
            .contains("ployd_edge_wakes_total 1\n")
    );
    // Requests right after, while the route map still says SLEEPING, go
    // straight through without another Wake.
    let got = get(&s.edge, HOST, "/again").await;
    assert_eq!(got.status, 200);
    assert_eq!(s.api.wakes.load(Ordering::SeqCst), 1);
    assert_eq!(s.edge.wake.held(), 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn waking_preview_that_already_answers_is_forwarded() {
    // The route map says WAKING (another replica asked) but the preview's
    // Service already accepts connections: one Wake from this replica (it
    // may hold none yet) and the request goes through at once. The release
    // by a RouteUpdate or a WakeResult alone is unit-tested in wake.rs.
    let s = setup(
        OnWake::Stall,
        pb::ServerState::Waking,
        true,
        settings(30, 10),
        |_| {},
    )
    .await;
    let got = get(&s.edge, HOST, "/x").await;
    assert_eq!(got.status, 200, "{}", got.text());
    assert!(got.text().starts_with("app /x"));
    tokio::time::sleep(Duration::from_millis(100)).await;
    assert_eq!(s.api.wakes.load(Ordering::SeqCst), 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn hold_queue_is_bounded_and_times_out_with_504() {
    let s = setup(
        OnWake::Stall,
        pb::ServerState::Sleeping,
        false,
        settings(2, 10),
        |_| {},
    )
    .await;
    s.edge.wake.set_limit(5);
    let mut tasks = Vec::new();
    for _ in 0..8 {
        let edge = Arc::clone(&s.edge);
        tasks.push(tokio::spawn(async move {
            let t = Instant::now();
            let got = get(&edge, HOST, "/").await;
            (
                got.status.as_u16(),
                got.header("retry-after").map(str::to_owned),
                t.elapsed(),
            )
        }));
    }
    let mut timeouts = 0;
    let mut busy = 0;
    for t in tasks {
        let (status, retry, took) = t.await.unwrap();
        match status {
            504 => {
                timeouts += 1;
                assert!(took >= Duration::from_millis(1900), "504 after {took:?}");
                assert!(took < Duration::from_secs(4), "504 after {took:?}");
            }
            503 => {
                busy += 1;
                assert!(retry.is_some());
                assert!(took < Duration::from_millis(500), "503 after {took:?}");
            }
            other => panic!("status {other}"),
        }
    }
    assert_eq!((timeouts, busy), (5, 3));
    assert_eq!(s.api.wakes.load(Ordering::SeqCst), 1);
    assert_eq!(s.edge.wake.held(), 0);
    let m = s.edge.metrics.render();
    assert!(m.contains("ployd_edge_wake_queue_full_total 3\n"), "{m}");
    assert!(m.contains("ployd_edge_wake_timeouts_total 1\n"), "{m}");
    // After the timeout, the next request starts a new flight.
    let _ = get(&s.edge, HOST, "/").await;
    assert_eq!(s.api.wakes.load(Ordering::SeqCst), 2);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn cap_full_serves_the_queued_page() {
    let s = setup(
        OnWake::Queued(3),
        pb::ServerState::Sleeping,
        false,
        settings(30, 10),
        |_| {},
    )
    .await;
    let t = Instant::now();
    let got = get(&s.edge, HOST, "/").await;
    assert!(t.elapsed() < Duration::from_secs(2));
    assert_eq!(got.status, 503);
    assert_eq!(got.header("retry-after"), Some("10"));
    assert_eq!(got.header("cache-control"), Some("no-store"));
    assert!(got.header("content-type").unwrap().starts_with("text/html"));
    let body = got.text();
    assert!(body.contains("Preview queued"), "{body}");
    assert!(body.contains("number 3"), "{body}");
    assert!(body.contains("http-equiv=\"refresh\""), "{body}");
    assert_eq!(s.api.wakes.load(Ordering::SeqCst), 1);

    // A route already in state QUEUED gets the page without a Wake.
    let q = setup(
        OnWake::Stall,
        pb::ServerState::Queued,
        false,
        settings(30, 10),
        |_| {},
    )
    .await;
    let got = get(&q.edge, HOST, "/").await;
    assert_eq!(got.status, 503);
    assert!(got.text().contains("Preview queued"));
    tokio::time::sleep(Duration::from_millis(100)).await;
    assert_eq!(q.api.wakes.load(Ordering::SeqCst), 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn failed_wake_is_said_and_escaped() {
    let s = setup(
        OnWake::Failed("environment is <deleted>"),
        pb::ServerState::Sleeping,
        false,
        settings(30, 10),
        |_| {},
    )
    .await;
    let got = get(&s.edge, HOST, "/").await;
    assert_eq!(got.status, 503);
    let body = got.text();
    assert!(body.contains("Preview unavailable"));
    assert!(body.contains("&lt;deleted&gt;"), "{body}");
    assert!(!body.contains("<deleted>"));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn proxied_preview_is_protected_like_spa_previews() {
    use base64::Engine;
    use base64::engine::general_purpose::URL_SAFE_NO_PAD;
    use ed25519_dalek::{Signer, SigningKey};

    let sk = SigningKey::from_bytes(&[9; 32]);
    let p = serde_json::json!({"h": HOST, "exp": 4_000_000_000_i64, "t": "team_1"}).to_string();
    let head = format!("v1.k1.{}", URL_SAFE_NO_PAD.encode(p));
    let tok = format!(
        "{head}.{}",
        URL_SAFE_NO_PAD.encode(sk.sign(head.as_bytes()).to_bytes())
    );
    let vk = sk.verifying_key().to_bytes().to_vec();
    let s = setup(
        OnWake::Start(Duration::ZERO),
        pb::ServerState::Running,
        true,
        pb::EdgeSettings {
            auth_url: "https://ployd.example/api/v1/edge/auth".into(),
            ..settings(30, 10)
        },
        move |snap| {
            snap.routes[0].protection = Some(pb::Protection {
                enabled: true,
                team_id: "team_1".into(),
            });
            snap.access_keys = vec![pb::AccessKey {
                key_id: "k1".into(),
                public_key: vk,
                not_after: None,
            }];
        },
    )
    .await;
    // Anonymous: sent to sign in; the app never sees the request.
    let got = get(&s.edge, HOST, "/secret").await;
    assert_eq!(got.status, 302);
    assert!(
        got.header("location")
            .unwrap()
            .starts_with("https://ployd.example/api/v1/edge/auth?host=")
    );
    // The sign-in callback sets the cookie on the preview's hostname.
    let got = get(
        &s.edge,
        HOST,
        &format!("/__ployd/auth?token={tok}&return=/secret"),
    )
    .await;
    assert_eq!(got.status, 302);
    assert!(got.header("set-cookie").unwrap().contains(&tok));
    // With it, the request reaches the app, without Ployd's cookie.
    let cookie = format!("__ployd_access={tok}; theirs=1");
    let got = request(&s.edge, "GET", HOST, "/secret", &[("cookie", &cookie)]).await;
    assert_eq!(got.status, 200, "{}", got.text());
    assert!(got.text().starts_with("app /secret"), "{}", got.text());
    assert!(got.text().ends_with("cookie=theirs=1"), "{}", got.text());
    // Responses of a protected preview are never kept by shared caches.
    assert_eq!(s.api.wakes.load(Ordering::SeqCst), 0);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn traffic_reports_requests_and_in_flight() {
    let s = setup(
        OnWake::Stall,
        pb::ServerState::Running,
        true,
        settings(30, 1),
        |_| {},
    )
    .await;
    for _ in 0..3 {
        assert_eq!(get(&s.edge, HOST, "/").await.status, 200);
    }
    // One slow request in flight across a report.
    let edge = Arc::clone(&s.edge);
    let slow = tokio::spawn(async move { get(&edge, HOST, "/slow").await.status });
    let start = Instant::now();
    loop {
        let seen = s.api.traffic.lock().unwrap().iter().any(|t| {
            t.environments
                .iter()
                .any(|e| e.environment_id == ENV && e.open_connections >= 1)
        });
        if seen {
            break;
        }
        assert!(
            start.elapsed() < Duration::from_secs(3),
            "no in-flight report"
        );
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    assert_eq!(slow.await.unwrap(), 200);
    let total: u64 = s
        .api
        .traffic
        .lock()
        .unwrap()
        .iter()
        .flat_map(|t| t.environments.iter())
        .filter(|e| e.environment_id == ENV)
        .map(|e| e.requests)
        .sum();
    assert!(total >= 4, "requests reported: {total}");
    assert_eq!(s.edge.traffic.in_flight(ENV), 0);
    // Reports carry their window and come every second here.
    assert!(
        s.api
            .traffic
            .lock()
            .unwrap()
            .iter()
            .all(|t| t.window_seconds <= 2)
    );
}
