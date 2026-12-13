// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Wiring: configuration from the environment, the cold start (disk, then
//! `routes/current.json`, then the stream), and the two listeners.

use std::convert::Infallible;
use std::net::SocketAddr;
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::Ordering;
use std::time::Duration;

use anyhow::{Context, Result};
use bytes::Bytes;
use http::{Request, Response, StatusCode};
use hyper::body::Incoming;
use hyper::service::service_fn;
use hyper_util::rt::{TokioExecutor, TokioIo};
use hyper_util::server::conn::auto;
use object_store::ObjectStore;
use object_store::aws::AmazonS3Builder;
use ployd_egress::{Cidr, Guard, Policy};
use tokio::net::TcpListener;

use crate::content::Content;
use crate::control::{self, ControlConfig};
use crate::geo::Geo;
use crate::metrics::Metrics;
use crate::proxy::{Proxy, full};
use crate::routes::{RouteTable, Routes, load_disk};
use crate::serve::{Body, Edge};

/// Everything ployd-edge reads from its environment.
pub struct Config {
    pub addr: SocketAddr,
    pub metrics_addr: SocketAddr,
    pub api_url: String,
    pub token: String,
    pub replica_id: String,
    pub state_dir: Option<PathBuf>,
    pub memory_cache_bytes: usize,
    pub disk_cache_bytes: u64,
    pub s3_endpoint: Option<String>,
    pub s3_bucket: String,
    pub s3_region: String,
    pub cluster_cidrs: Vec<Cidr>,
    pub egress_allow_hosts: Vec<String>,
    /// PLOYD_EDGE_GEOIP_DB: a MaxMind-format country database (crate::geo).
    pub geoip_db: Option<PathBuf>,
    /// PLOYD_EDGE_WAKE_QUEUE: requests held per replica while previews
    /// wake (default 1000).
    pub wake_queue: usize,
}

fn env_or(name: &str, default: &str) -> String {
    std::env::var(name)
        .ok()
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| default.to_owned())
}

fn list(name: &str) -> Vec<String> {
    std::env::var(name)
        .unwrap_or_default()
        .split(',')
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .collect()
}

impl Config {
    pub fn from_env() -> Result<Self> {
        let mb = |name: &str, default: u64| -> Result<u64> {
            env_or(name, &default.to_string())
                .parse::<u64>()
                .with_context(|| format!("{name} must be a number of MiB"))
                .map(|v| v * 1024 * 1024)
        };
        let cluster_cidrs = list("PLOYD_EDGE_CLUSTER_CIDRS")
            .iter()
            .map(|c| {
                c.parse::<Cidr>()
                    .map_err(|_| anyhow::anyhow!("PLOYD_EDGE_CLUSTER_CIDRS: bad CIDR {c:?}"))
            })
            .collect::<Result<_>>()?;
        Ok(Config {
            addr: env_or("PLOYD_EDGE_ADDR", "0.0.0.0:8080")
                .parse()
                .context("PLOYD_EDGE_ADDR")?,
            metrics_addr: env_or("PLOYD_EDGE_METRICS_ADDR", "0.0.0.0:9091")
                .parse()
                .context("PLOYD_EDGE_METRICS_ADDR")?,
            api_url: env_or("PLOYD_API_GRPC", "http://ployd-api.ployd-system:9090"),
            token: std::env::var("PLOYD_EDGE_TOKEN").unwrap_or_default(),
            replica_id: env_or("PLOYD_EDGE_REPLICA_ID", &env_or("HOSTNAME", "ployd-edge")),
            state_dir: Some(PathBuf::from(env_or(
                "PLOYD_EDGE_STATE_DIR",
                "/var/lib/ployd-edge",
            ))),
            memory_cache_bytes: mb("PLOYD_EDGE_MEMORY_CACHE_MB", 256)? as usize,
            disk_cache_bytes: mb("PLOYD_EDGE_DISK_CACHE_MB", 2048)?,
            s3_endpoint: std::env::var("PLOYD_S3_ENDPOINT")
                .ok()
                .filter(|s| !s.is_empty()),
            s3_bucket: env_or("PLOYD_S3_BUCKET", "ployd"),
            s3_region: env_or("PLOYD_S3_REGION", "us-east-1"),
            cluster_cidrs,
            egress_allow_hosts: list("PLOYD_EDGE_EGRESS_ALLOW_HOSTS"),
            geoip_db: std::env::var("PLOYD_EDGE_GEOIP_DB")
                .ok()
                .filter(|s| !s.is_empty())
                .map(PathBuf::from),
            wake_queue: env_or(
                "PLOYD_EDGE_WAKE_QUEUE",
                &crate::wake::DEFAULT_QUEUE.to_string(),
            )
            .parse()
            .context("PLOYD_EDGE_WAKE_QUEUE must be a number")?,
        })
    }

    /// The S3-compatible store (path-style; credentials from `AWS_*`).
    pub fn store(&self) -> Result<Arc<dyn ObjectStore>> {
        let mut b = AmazonS3Builder::from_env()
            .with_bucket_name(&self.s3_bucket)
            .with_region(&self.s3_region)
            .with_virtual_hosted_style_request(false);
        if let Some(ep) = &self.s3_endpoint {
            b = b
                .with_endpoint(ep)
                .with_allow_http(ep.starts_with("http://"));
        }
        Ok(Arc::new(b.build().context("configuring S3")?))
    }

    pub fn guard(&self) -> Guard {
        Guard::new(Policy {
            cluster_cidrs: self.cluster_cidrs.clone(),
            allow_hosts: self.egress_allow_hosts.clone(),
            ..Default::default()
        })
    }
}

/// Builds the shared state and loads the route map: the disk copy first,
/// then `routes/current.json` when it is newer. Does not wait for the
/// control stream.
pub async fn bootstrap(
    store: Arc<dyn ObjectStore>,
    state_dir: Option<PathBuf>,
    memory_cache_bytes: usize,
    guard: Option<Guard>,
) -> Result<Arc<Edge>> {
    bootstrap_with_geo(store, state_dir, memory_cache_bytes, guard, Geo::none()).await
}

/// [`bootstrap`] with a GeoIP database for the proxy's geo headers.
pub async fn bootstrap_with_geo(
    store: Arc<dyn ObjectStore>,
    state_dir: Option<PathBuf>,
    memory_cache_bytes: usize,
    guard: Option<Guard>,
    geo: Geo,
) -> Result<Arc<Edge>> {
    let metrics = Arc::new(Metrics::default());
    let routes = Arc::new(Routes::new(Arc::clone(&metrics)));
    if let Some(dir) = &state_dir {
        if let Some(snap) = load_disk(dir) {
            log(&format!(
                "loaded last-known-good route map (revision {}, {} routes) from disk",
                snap.revision,
                snap.routes.len()
            ));
            routes.install(RouteTable::from_snapshot(snap));
        }
        routes.spawn_persister(dir.clone());
    }
    let content = Arc::new(Content::new(
        Arc::clone(&store),
        state_dir.as_deref(),
        memory_cache_bytes,
        Arc::clone(&metrics),
    ));
    let proxy = match guard {
        Some(g) => Some(
            Proxy::new(g, Duration::from_secs(60))
                .context("TLS roots")?
                .with_geo(geo),
        ),
        None => None,
    };
    let edge = Arc::new(Edge::new(routes, content, proxy, metrics));
    match control::load_from_store(&edge, &store).await {
        Ok(true) => log(&format!(
            "loaded {} (revision {})",
            control::ROUTES_KEY,
            edge.routes.current().revision
        )),
        Ok(false) => {}
        Err(e) => log(&format!("reading {}: {e}", control::ROUTES_KEY)),
    }
    Ok(edge)
}

fn log(m: &str) {
    crate::log(m);
}

/// Serves `edge` on `listener` until `shutdown` resolves, then lets open
/// connections finish (up to 25 s).
pub async fn serve_http(
    listener: TcpListener,
    edge: Arc<Edge>,
    shutdown: impl std::future::Future<Output = ()>,
) {
    let graceful = hyper_util::server::graceful::GracefulShutdown::new();
    let builder = auto::Builder::new(TokioExecutor::new());
    tokio::pin!(shutdown);
    loop {
        tokio::select! {
            accepted = listener.accept() => {
                let Ok((stream, _)) = accepted else { continue };
                let _ = stream.set_nodelay(true);
                let edge = Arc::clone(&edge);
                let svc = service_fn(move |req: Request<Incoming>| {
                    let edge = Arc::clone(&edge);
                    async move { Ok::<_, Infallible>(edge.handle(req).await) }
                });
                let conn = builder.serve_connection(TokioIo::new(stream), svc).into_owned();
                let conn = graceful.watch(conn);
                tokio::spawn(async move {
                    let _ = conn.await;
                });
            }
            () = &mut shutdown => break,
        }
    }
    let _ = tokio::time::timeout(Duration::from_secs(25), graceful.shutdown()).await;
}

/// `/metrics`, `/healthz` and `/readyz`.
pub async fn serve_admin(listener: TcpListener, edge: Arc<Edge>) {
    let builder = auto::Builder::new(TokioExecutor::new());
    loop {
        let Ok((stream, _)) = listener.accept().await else {
            continue;
        };
        let edge = Arc::clone(&edge);
        let svc = service_fn(move |req: Request<Incoming>| {
            let edge = Arc::clone(&edge);
            async move { Ok::<_, Infallible>(admin(&edge, req.uri().path())) }
        });
        let conn = builder
            .serve_connection(TokioIo::new(stream), svc)
            .into_owned();
        tokio::spawn(async move {
            let _ = conn.await;
        });
    }
}

fn admin(edge: &Edge, path: &str) -> Response<Body> {
    let (status, body) = match path {
        "/metrics" => (StatusCode::OK, edge.metrics.render()),
        "/healthz" => (StatusCode::OK, "ok\n".to_owned()),
        "/readyz" if edge.metrics.ready.load(Ordering::Relaxed) => {
            (StatusCode::OK, "ready\n".to_owned())
        }
        "/readyz" => (
            StatusCode::SERVICE_UNAVAILABLE,
            "no route map loaded yet\n".to_owned(),
        ),
        _ => (StatusCode::NOT_FOUND, "not found\n".to_owned()),
    };
    let mut r = Response::new(full(Bytes::from(body)));
    *r.status_mut() = status;
    r
}

/// The `serve` command: runs until SIGTERM or Ctrl-C.
pub async fn run(cfg: Config) -> Result<()> {
    let store = cfg.store()?;
    let edge = bootstrap_with_geo(
        store,
        cfg.state_dir.clone(),
        cfg.memory_cache_bytes,
        Some(cfg.guard()),
        Geo::open(cfg.geoip_db.as_deref()),
    )
    .await?;
    edge.wake.set_limit(cfg.wake_queue);
    let listener = TcpListener::bind(cfg.addr)
        .await
        .with_context(|| format!("listening on {}", cfg.addr))?;
    let admin_listener = TcpListener::bind(cfg.metrics_addr)
        .await
        .with_context(|| format!("listening on {}", cfg.metrics_addr))?;
    log(&format!(
        "{} serving on {}, metrics on {}",
        crate::banner(),
        cfg.addr,
        cfg.metrics_addr
    ));
    tokio::spawn(serve_admin(admin_listener, Arc::clone(&edge)));
    if cfg.token.is_empty() {
        log("PLOYD_EDGE_TOKEN is not set: not connecting to ployd-api");
    } else {
        tokio::spawn(control::run(
            Arc::clone(&edge),
            ControlConfig {
                url: cfg.api_url.clone(),
                token: cfg.token.clone(),
                replica_id: cfg.replica_id.clone(),
            },
        ));
    }
    tokio::spawn(control::poll_store(Arc::clone(&edge)));
    {
        let content = Arc::clone(&edge.content);
        let max = cfg.disk_cache_bytes;
        tokio::spawn(async move {
            loop {
                let c = Arc::clone(&content);
                let _ = tokio::task::spawn_blocking(move || c.trim_disk(max)).await;
                tokio::time::sleep(Duration::from_secs(60)).await;
            }
        });
    }
    serve_http(listener, edge, shutdown_signal()).await;
    log("stopped");
    Ok(())
}

async fn shutdown_signal() {
    let ctrl_c = tokio::signal::ctrl_c();
    #[cfg(unix)]
    {
        let mut term = tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate())
            .expect("SIGTERM handler");
        tokio::select! {
            _ = ctrl_c => {}
            _ = term.recv() => {}
        }
    }
    #[cfg(not(unix))]
    let _ = ctrl_c.await;
}
