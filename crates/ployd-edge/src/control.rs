// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The client side of the edge control stream (`contracts/edge.proto`):
//! one bidirectional stream to ployd-api, a bearer token on it, Hello first,
//! then snapshots and updates down and Ack and Traffic up. Reconnects with
//! jittered exponential backoff. While the stream is down, the replica keeps
//! serving the map it has and re-reads `routes/current.json` now and then.

use std::sync::Arc;
use std::sync::atomic::Ordering;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use object_store::path::Path as ObjPath;
use object_store::{ObjectStore, ObjectStoreExt};
use pb::edge_control_service_client::EdgeControlServiceClient;
use pb::{session_request, session_response};
use ployd_proto::edge::v1 as pb;
use tokio::sync::mpsc;
use tokio_stream::wrappers::ReceiverStream;
use tonic::metadata::MetadataValue;
use tonic::transport::Endpoint;

use crate::routes::{RouteTable, parse_json};
use crate::serve::Edge;

pub const ROUTES_KEY: &str = "routes/current.json";
const MIN_BACKOFF: Duration = Duration::from_millis(250);
const MAX_BACKOFF: Duration = Duration::from_secs(30);
const STORE_POLL: Duration = Duration::from_secs(30);

pub struct ControlConfig {
    /// e.g. http://ployd-api.ployd-system:9090
    pub url: String,
    pub token: String,
    pub replica_id: String,
}

/// Loads `routes/current.json` and installs it when it is newer than the map
/// in use (or when none is loaded). A missing object on a fresh install
/// counts as an empty map. Returns whether a stored map was installed.
pub async fn load_from_store(edge: &Edge, store: &Arc<dyn ObjectStore>) -> Result<bool, String> {
    let bytes = match store.get(&ObjPath::from(ROUTES_KEY)).await {
        Ok(g) => g.bytes().await.map_err(|e| e.to_string())?,
        Err(object_store::Error::NotFound { .. }) => {
            if !edge.routes.is_loaded() {
                crate::log(&format!(
                    "no {ROUTES_KEY} yet: starting with an empty route map"
                ));
                edge.routes.install(RouteTable::default());
            }
            return Ok(false);
        }
        Err(e) => return Err(e.to_string()),
    };
    let snap = parse_json(&bytes)?;
    let cur = edge.routes.current();
    if !edge.routes.is_loaded() || snap.revision > cur.revision {
        edge.routes.install(RouteTable::from_snapshot(snap));
        return Ok(true);
    }
    Ok(false)
}

fn jitter(d: Duration) -> Duration {
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |t| t.subsec_nanos());
    // 50% to 100% of d.
    d / 2 + d.mul_f64(f64::from(nanos % 1000) / 2000.0)
}

/// Runs the control stream until the process ends.
pub async fn run(edge: Arc<Edge>, cfg: ControlConfig) {
    let mut backoff = MIN_BACKOFF;
    loop {
        let res = session(&edge, &cfg, &mut backoff).await;
        edge.metrics
            .control_connected
            .store(false, Ordering::Relaxed);
        if let Err(e) = res {
            crate::log(&format!("control stream: {e}; retrying in ~{backoff:?}"));
        }
        tokio::time::sleep(jitter(backoff)).await;
        backoff = (backoff * 2).min(MAX_BACKOFF);
    }
}

/// While the stream is down, re-reads routes/current.json every 30 s.
pub async fn poll_store(edge: Arc<Edge>) {
    let store = Arc::clone(edge.content.store());
    loop {
        tokio::time::sleep(STORE_POLL).await;
        if edge.metrics.control_connected.load(Ordering::Relaxed) {
            continue;
        }
        if let Err(e) = load_from_store(&edge, &store).await {
            crate::log(&format!("reading {ROUTES_KEY}: {e}"));
        }
    }
}

async fn session(
    edge: &Arc<Edge>,
    cfg: &ControlConfig,
    backoff: &mut Duration,
) -> Result<(), String> {
    let channel = Endpoint::from_shared(cfg.url.clone())
        .map_err(|e| format!("bad PLOYD_API_GRPC: {e}"))?
        .connect_timeout(Duration::from_secs(5))
        .tcp_keepalive(Some(Duration::from_secs(30)))
        .http2_keep_alive_interval(Duration::from_secs(15))
        .keep_alive_timeout(Duration::from_secs(10))
        .keep_alive_while_idle(true)
        .connect()
        .await
        .map_err(|e| format!("connecting to {}: {e}", cfg.url))?;
    let bearer: MetadataValue<_> = format!("Bearer {}", cfg.token)
        .parse()
        .map_err(|_| "PLOYD_EDGE_TOKEN is not a valid header value".to_owned())?;
    let mut client =
        EdgeControlServiceClient::with_interceptor(channel, move |mut req: tonic::Request<()>| {
            req.metadata_mut().insert("authorization", bearer.clone());
            Ok(req)
        });

    let (tx, rx) = mpsc::channel::<pb::SessionRequest>(64);
    let have = edge.routes.current().revision;
    send(
        &tx,
        session_request::Msg::Hello(pb::Hello {
            replica_id: cfg.replica_id.clone(),
            version: crate::VERSION.to_owned(),
            have_revision: have,
        }),
    )
    .await?;
    let mut inbound = client
        .session(ReceiverStream::new(rx))
        .await
        .map_err(|s| format!("opening session: {s}"))?
        .into_inner();
    edge.metrics
        .control_connected
        .store(true, Ordering::Relaxed);
    edge.metrics
        .control_connects
        .fetch_add(1, Ordering::Relaxed);
    crate::log(&format!("control stream to {} open", cfg.url));
    // Wakes go up this stream until it ends.
    edge.wake.connected(tx.clone());
    struct Disconnect<'a>(&'a Edge);
    impl Drop for Disconnect<'_> {
        fn drop(&mut self) {
            self.0.wake.disconnected();
        }
    }
    let _disconnect = Disconnect(edge);

    let mut window_start = tokio::time::Instant::now();
    let mut ticker = tokio::time::interval(report_interval(edge));
    ticker.tick().await;
    loop {
        tokio::select! {
            msg = inbound.message() => {
                let msg = msg.map_err(|s| format!("stream: {s}"))?;
                let Some(msg) = msg else { return Err("closed by ployd-api".into()) };
                // A message arrived: the stream works, so the next failure
                // starts the backoff from the bottom again.
                *backoff = MIN_BACKOFF;
                if let Some(rev) = apply(edge, msg) {
                    send(&tx, session_request::Msg::Ack(pb::Ack { revision: rev })).await?;
                }
                let want = report_interval(edge);
                if want != ticker.period() {
                    ticker = tokio::time::interval(want);
                    ticker.tick().await;
                }
            }
            _ = ticker.tick() => {
                // Requests in the window and, for proxied previews, the
                // requests still in flight (open_connections).
                let environments = edge.take_traffic();
                let window = window_start.elapsed().as_secs() as u32;
                window_start = tokio::time::Instant::now();
                send(&tx, session_request::Msg::Traffic(pb::Traffic {
                    environments,
                    window_seconds: window,
                })).await?;
            }
        }
    }
}

fn report_interval(edge: &Edge) -> Duration {
    match edge.routes.current().settings.traffic_report_seconds {
        0 => Duration::from_secs(10),
        n => Duration::from_secs(u64::from(n)),
    }
}

async fn send(
    tx: &mpsc::Sender<pb::SessionRequest>,
    msg: session_request::Msg,
) -> Result<(), String> {
    tx.send(pb::SessionRequest { msg: Some(msg) })
        .await
        .map_err(|_| "stream closed".to_owned())
}

/// Applies one message; returns the revision to acknowledge.
pub fn apply(edge: &Edge, msg: pb::SessionResponse) -> Option<u64> {
    match msg.msg? {
        session_response::Msg::Snapshot(s) => {
            let rev = s.revision;
            edge.routes.install(RouteTable::from_snapshot(s));
            Some(rev)
        }
        session_response::Msg::Update(u) => {
            let rev = u.revision;
            let warm = u.route.clone().filter(|_| !u.removed);
            edge.routes.update(u);
            // Fetch the new manifest now, so the first request after the
            // swap does not wait for it.
            if let Some(route) = warm
                && let Some(key) = RouteTable::manifest_keys(&route).into_iter().next()
            {
                let content = Arc::clone(&edge.content);
                tokio::spawn(async move {
                    let _ = content.manifest(&key).await;
                });
            }
            Some(rev)
        }
        session_response::Msg::Invalidate(i) => {
            let host = crate::routes::normalize_host(&i.hostname);
            if let Some(route) = edge.routes.current().get(&host) {
                for k in RouteTable::manifest_keys(route) {
                    edge.content.forget_manifest(&k);
                }
            }
            Some(i.revision)
        }
        // Ends (or not) the single-flight wake of a server-app preview.
        session_response::Msg::WakeResult(r) => {
            edge.wake.result(&r);
            None
        }
    }
}
