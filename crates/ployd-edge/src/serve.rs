// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Answers one request: hostname → route → manifest, then the manifest's
//! rules in the contract's order (redirects, rewrites, files, fallback),
//! with headers applied to whatever is served.
//!
//! `/__ployd/*` is answered here and nowhere else: it is matched before any
//! rule, so no rewrite can forward it to an app or a proxy target.

use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::Ordering;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use bytes::Bytes;
use http::header::{self, HeaderMap, HeaderName, HeaderValue};
use http::{Method, Request, Response, StatusCode};
use http_body_util::BodyExt;
use percent_encoding::{AsciiSet, CONTROLS, percent_decode_str, utf8_percent_encode};
use ployd_proto::edge::v1 as pb;

use crate::access;
use crate::content::{Content, FetchError};
use crate::manifest::{FileEntry, Manifest, match_pattern, substitute};
use crate::metrics::Metrics;
use crate::proxy::{Proxy, full};
use crate::routes::{RouteTable, Routes, normalize_host};
use crate::traffic::Traffic;
use crate::upstream::{self, Upstream};
use crate::wake::{self, Outcome, Waker};

pub type BoxError = Box<dyn std::error::Error + Send + Sync>;
pub type Body = http_body_util::combinators::BoxBody<Bytes, BoxError>;

pub const IMMUTABLE: &str = "public, max-age=31536000, immutable";
pub const NO_CACHE: &str = "no-cache";
pub const REVALIDATE: &str = "public, max-age=0, must-revalidate";

/// Characters escaped in a query value we build.
const QUERY: &AsciiSet = &CONTROLS
    .add(b' ')
    .add(b'"')
    .add(b'#')
    .add(b'%')
    .add(b'&')
    .add(b'+')
    .add(b'<')
    .add(b'=')
    .add(b'>')
    .add(b'?');

pub fn text(status: StatusCode, body: &'static str) -> Response<Body> {
    let mut r = Response::new(full(Bytes::from_static(body.as_bytes())));
    *r.status_mut() = status;
    r.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    r.headers_mut()
        .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    r
}

fn empty(status: StatusCode) -> Response<Body> {
    let mut r = Response::new(full(Bytes::new()));
    *r.status_mut() = status;
    r
}

fn now_unix() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| d.as_secs() as i64)
}

/// Shared state for every request.
pub struct Edge {
    pub routes: Arc<Routes>,
    pub content: Arc<Content>,
    pub proxy: Option<Proxy>,
    pub metrics: Arc<Metrics>,
    /// Requests per environment since the last Traffic report, and
    /// requests in flight to server-app previews.
    pub traffic: Traffic,
    /// Single-flight wakes of sleeping server-app previews (WP-14).
    pub wake: Waker,
    /// Forwards to server-app previews' Services.
    pub upstream: Upstream,
}

impl Edge {
    pub fn new(
        routes: Arc<Routes>,
        content: Arc<Content>,
        proxy: Option<Proxy>,
        metrics: Arc<Metrics>,
    ) -> Self {
        let wake = Waker::new(wake::DEFAULT_QUEUE, Arc::clone(&metrics));
        Edge {
            routes,
            content,
            proxy,
            metrics,
            traffic: Traffic::default(),
            wake,
            upstream: Upstream::new(),
        }
    }

    /// The Traffic report since the last call (requests, and requests in
    /// flight to proxied previews).
    pub fn take_traffic(&self) -> Vec<pb::EnvironmentTraffic> {
        self.traffic.take()
    }

    pub async fn handle<B>(&self, req: Request<B>) -> Response<Body>
    where
        B: http_body::Body<Data = Bytes> + Send + Sync + 'static,
        B::Error: Into<BoxError>,
    {
        let start = Instant::now();
        let req = req.map(|b| b.map_err(Into::into).boxed());
        let resp = self.dispatch(req).await;
        self.metrics
            .observe(resp.status().as_u16(), start.elapsed().as_secs_f64());
        resp
    }

    async fn dispatch(&self, req: Request<Body>) -> Response<Body> {
        let host = req
            .headers()
            .get(header::HOST)
            .and_then(|h| h.to_str().ok())
            .or_else(|| req.uri().host())
            .map(normalize_host)
            .unwrap_or_default();
        let table = self.routes.current();
        let Some(route) = table.get(&host).cloned() else {
            return text(
                StatusCode::NOT_FOUND,
                "No app is deployed at this address.\n",
            );
        };
        let raw_path = req.uri().path().to_owned();
        let Ok(path) = percent_decode_str(&raw_path).decode_utf8() else {
            return text(StatusCode::BAD_REQUEST, "Bad request\n");
        };
        let path = path.into_owned();

        if raw_path == "/__ployd" || raw_path.starts_with("/__ployd/") {
            return self.internal(&req, &host, &route, &table, &raw_path).await;
        }
        if let Some(r) = self.check_access(&req, &host, &route, &table) {
            return r;
        }
        // Only requests that passed the access check count as activity.
        if !route.environment_id.is_empty() {
            self.traffic.request(&route.environment_id);
        }
        let mut resp = match &route.target {
            Some(pb::route::Target::Spa(_)) => self.spa(req, &route, &raw_path, &path).await,
            // A protected production app is routed here whole (the operator
            // sends it through the edge), so proxy it like a preview.
            Some(pb::route::Target::Server(t))
                if is_preview(&route) || access::protected(&route) =>
            {
                self.server_preview(req, &route, t, &table, &raw_path, &path)
                    .await
            }
            Some(pb::route::Target::Server(t)) => {
                self.server_static(&req, t, &raw_path, &path).await
            }
            None => text(
                StatusCode::NOT_FOUND,
                "No app is deployed at this address.\n",
            ),
        };
        if access::protected(&route) {
            privatize(resp.headers_mut());
        }
        resp
    }

    /// `None` when the visitor may pass.
    fn check_access(
        &self,
        req: &Request<Body>,
        host: &str,
        route: &pb::Route,
        table: &RouteTable,
    ) -> Option<Response<Body>> {
        if !access::protected(route) {
            return None;
        }
        let team = route.protection.as_ref().map_or("", |p| p.team_id.as_str());
        let ok = req
            .headers()
            .get_all(header::COOKIE)
            .iter()
            .filter_map(|v| v.to_str().ok())
            .filter_map(|v| access::cookie(v, access::COOKIE))
            .any(|t| access::verify(t, &table.access_keys, host, team, now_unix()).is_ok());
        if ok {
            return None;
        }
        let auth = &table.settings.auth_url;
        if auth.is_empty() {
            return Some(text(
                StatusCode::UNAUTHORIZED,
                "This preview is private. Sign in to Ployd or use a share link.\n",
            ));
        }
        let ret = req
            .uri()
            .path_and_query()
            .map_or("/", |p| p.as_str())
            .to_owned();
        let sep = if auth.contains('?') { '&' } else { '?' };
        let loc = format!(
            "{auth}{sep}host={}&return={}",
            utf8_percent_encode(host, QUERY),
            utf8_percent_encode(&ret, QUERY)
        );
        let mut r = empty(StatusCode::FOUND);
        if let Ok(v) = HeaderValue::from_str(&loc) {
            r.headers_mut().insert(header::LOCATION, v);
        }
        r.headers_mut()
            .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
        Some(r)
    }

    async fn internal(
        &self,
        req: &Request<Body>,
        host: &str,
        route: &pb::Route,
        table: &RouteTable,
        path: &str,
    ) -> Response<Body> {
        if path == "/__ployd/auth" {
            return self.auth_callback(req, host, route, table);
        }
        if let Some(r) = self.check_access(req, host, route, table) {
            return r;
        }
        if path == "/__ployd/env.js" && matches!(*req.method(), Method::GET | Method::HEAD) {
            let keys = RouteTable::manifest_keys(route);
            let Some(key) = keys.first() else {
                return text(StatusCode::NOT_FOUND, "Not found\n");
            };
            let m = match self.content.manifest(key).await {
                Ok(m) => m,
                Err(e) => return unavailable(&e),
            };
            let Some(env) = m.public_env() else {
                return text(StatusCode::NOT_FOUND, "Not found\n");
            };
            let js = env_js(env);
            let etag = format!("\"env-{}\"", short_hash(js.as_bytes()));
            let mut r = if if_none_match(req.headers(), &etag) {
                empty(StatusCode::NOT_MODIFIED)
            } else {
                let len = js.len();
                let mut r = Response::new(if req.method() == Method::HEAD {
                    full(Bytes::new())
                } else {
                    full(Bytes::from(js))
                });
                r.headers_mut().insert(
                    header::CONTENT_TYPE,
                    HeaderValue::from_static("text/javascript; charset=utf-8"),
                );
                r.headers_mut()
                    .insert(header::CONTENT_LENGTH, HeaderValue::from(len));
                r
            };
            let h = r.headers_mut();
            h.insert(header::CACHE_CONTROL, HeaderValue::from_static(NO_CACHE));
            if let Ok(v) = HeaderValue::from_str(&etag) {
                h.insert(header::ETAG, v);
            }
            if access::protected(route) {
                privatize(h);
            }
            return r;
        }
        text(StatusCode::NOT_FOUND, "Not found\n")
    }

    /// `/__ployd/auth?token=..&return=/path`: a sign-in redirect from
    /// ployd-api or a share link. Sets the access cookie for this hostname.
    fn auth_callback(
        &self,
        req: &Request<Body>,
        host: &str,
        route: &pb::Route,
        table: &RouteTable,
    ) -> Response<Body> {
        let q = query_pairs(req.uri().query().unwrap_or(""));
        let token = q.get("token").map_or("", String::as_str);
        let team = route.protection.as_ref().map_or("", |p| p.team_id.as_str());
        let now = now_unix();
        let exp = match access::verify(token, &table.access_keys, host, team, now) {
            Ok(exp) => exp,
            Err(why) => {
                crate::log(&format!("access token refused for {host}: {why}"));
                return text(
                    StatusCode::FORBIDDEN,
                    "This link is not valid or has expired.\n",
                );
            }
        };
        let ret = q.get("return").map_or("/", String::as_str);
        // A return that needed cleaning was an attempt to leave the host.
        let ret = match local_location(ret) {
            l if l == ret && ret.starts_with('/') => l,
            _ => "/".to_owned(),
        };
        let mut r = empty(StatusCode::FOUND);
        let h = r.headers_mut();
        if let Ok(v) = HeaderValue::from_str(&ret) {
            h.insert(header::LOCATION, v);
        }
        let cookie = format!(
            "{}={token}; Path=/; Max-Age={}; HttpOnly; Secure; SameSite=Lax",
            access::COOKIE,
            exp - now
        );
        if let Ok(v) = HeaderValue::from_str(&cookie) {
            h.insert(header::SET_COOKIE, v);
        }
        h.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
        r
    }

    async fn spa(
        &self,
        req: Request<Body>,
        route: &pb::Route,
        raw_path: &str,
        path: &str,
    ) -> Response<Body> {
        let keys = RouteTable::manifest_keys(route);
        let m = match self.content.manifest(&keys[0]).await {
            Ok(m) => m,
            Err(e) => return unavailable(&e),
        };
        let query = req.uri().query().map(str::to_owned);

        for r in &m.redirects {
            if let Some(p) = match_pattern(&r.source, raw_path) {
                let mut dest = substitute(&r.destination, &p);
                if let Some(q) = &query
                    && !dest.contains('?')
                {
                    dest = format!("{dest}?{q}");
                }
                if dest.starts_with(['/', '\\']) {
                    dest = local_location(&dest);
                }
                let status = StatusCode::from_u16(r.status)
                    .ok()
                    .filter(StatusCode::is_redirection)
                    .unwrap_or(StatusCode::FOUND);
                let mut resp = empty(status);
                if let Ok(v) = HeaderValue::from_str(&dest) {
                    resp.headers_mut().insert(header::LOCATION, v);
                }
                apply_rules(&m, raw_path, resp.headers_mut());
                return resp;
            }
        }

        for r in &m.routes {
            if let Some(p) = match_pattern(&r.source, raw_path) {
                let dest = substitute(&r.destination, &p);
                if dest.starts_with("http://") || dest.starts_with("https://") {
                    let target = match &query {
                        Some(q) if !dest.contains('?') => format!("{dest}?{q}"),
                        _ => dest,
                    };
                    let Some(proxy) = &self.proxy else {
                        return text(StatusCode::BAD_GATEWAY, "Bad gateway\n");
                    };
                    self.metrics.proxied.fetch_add(1, Ordering::Relaxed);
                    let resp = proxy.forward(req, &target).await;
                    if resp.headers().contains_key("x-ployd-error") {
                        self.metrics.proxy_refused.fetch_add(1, Ordering::Relaxed);
                    }
                    return resp;
                }
                let dest_path = dest.split('?').next().unwrap_or("/");
                let decoded = percent_decode_str(dest_path).decode_utf8_lossy();
                if !is_read(req.method()) {
                    return method_not_allowed();
                }
                return match lookup(&m, &decoded) {
                    Some(f) => {
                        self.file(&req, &m, raw_path, &decoded, f, StatusCode::OK)
                            .await
                    }
                    None => self.not_found(&req, &m, raw_path).await,
                };
            }
        }

        if !is_read(req.method()) {
            return method_not_allowed();
        }
        if let Some(f) = lookup(&m, path) {
            return self.file(&req, &m, raw_path, path, f, StatusCode::OK).await;
        }
        // Version skew: a hashed asset an open tab asks for may only be in
        // one of the previous manifests of this environment.
        if is_hashed(path) {
            for k in keys.iter().skip(1) {
                if let Ok(prev) = self.content.manifest(k).await
                    && let Some(f) = prev.files.get(path)
                    && !f.content_type.starts_with("text/html")
                {
                    return self.file(&req, &m, raw_path, path, f, StatusCode::OK).await;
                }
            }
        }
        if let Some(fb) = &m.fallback
            && !has_extension(path)
            && let Some(f) = m.files.get(fb)
        {
            return self.file(&req, &m, raw_path, fb, f, StatusCode::OK).await;
        }
        self.not_found(&req, &m, raw_path).await
    }

    /// A server app's static mounts (WP-15: Next.js `_next/static` and
    /// `public/`, uploaded by ployd-sync). The Gateway sends only these
    /// paths here; the pods serve everything else. A mount whose prefix
    /// ends in `/` is a directory, any other is one file.
    async fn server_static(
        &self,
        req: &Request<Body>,
        t: &pb::ServerTarget,
        raw_path: &str,
        path: &str,
    ) -> Response<Body> {
        let Some(mount) = static_mount(t, path) else {
            return text(
                StatusCode::NOT_FOUND,
                "This path is served by the app, not the edge.\n",
            );
        };
        if !is_read(req.method()) {
            return method_not_allowed();
        }
        let m = match self.content.manifest(&mount.manifest_key).await {
            Ok(m) => m,
            Err(e) => return unavailable(&e),
        };
        match m.files.get(path) {
            Some(f) => self.file(req, &m, raw_path, path, f, StatusCode::OK).await,
            None => text(StatusCode::NOT_FOUND, "Not found\n"),
        }
    }

    /// A server-app preview (WP-14): the Gateway sends its every request
    /// here. Static mounts come from object storage; everything else goes
    /// to the preview's Service, waking it first when it sleeps.
    async fn server_preview(
        &self,
        req: Request<Body>,
        route: &pb::Route,
        t: &pb::ServerTarget,
        table: &RouteTable,
        raw_path: &str,
        path: &str,
    ) -> Response<Body> {
        if static_mount(t, path).is_some() {
            return self.server_static(&req, t, raw_path, path).await;
        }
        let env = route.environment_id.as_str();
        let in_flight = self.traffic.start(env);
        let resp = match pb::ServerState::try_from(t.state) {
            Ok(pb::ServerState::Queued) => queued_page(0),
            Ok(pb::ServerState::Sleeping | pb::ServerState::Waking)
                if !self.wake.recently_awake(env) =>
            {
                self.hold(req, route, t, table).await
            }
            _ => self.forward(req, t, false).await,
        };
        // In flight until the body is sent (a stream counts while open).
        resp.map(|b| {
            b.map_frame(move |f| {
                let _keep = &in_flight;
                f
            })
            .boxed()
        })
    }

    /// Holds `req` while the preview wakes, then forwards it.
    async fn hold(
        &self,
        req: Request<Body>,
        route: &pb::Route,
        t: &pb::ServerTarget,
        table: &RouteTable,
    ) -> Response<Body> {
        let Some(held) = self.wake.hold() else {
            crate::log(&format!(
                "wake queue full ({} held): refusing a request for {}",
                self.wake.limit(),
                route.hostname
            ));
            return busy_page();
        };
        let timeout = match table.settings.wake_timeout_seconds {
            0 => wake::DEFAULT_TIMEOUT,
            n => Duration::from_secs(u64::from(n)),
        };
        let target = wake::Target {
            environment_id: route.environment_id.clone(),
            hostname: normalize_host(&route.hostname),
            service: service_of(t),
        };
        let mut rx = self.wake.join(&self.routes, &target, timeout);
        let outcome = tokio::time::timeout(timeout, wake::outcome(&mut rx))
            .await
            .ok()
            .flatten();
        drop(held);
        match outcome {
            Some(Outcome::Ready) => self.forward(req, t, true).await,
            Some(Outcome::Queued(pos)) => queued_page(pos),
            Some(Outcome::Failed(msg)) => {
                crate::log(&format!("wake of {} failed: {msg}", route.hostname));
                failed_page(&msg)
            }
            None => starting_page(),
        }
    }

    async fn forward(
        &self,
        req: Request<Body>,
        t: &pb::ServerTarget,
        retry: bool,
    ) -> Response<Body> {
        let Some((host, port)) = service_of(t) else {
            return text(
                StatusCode::BAD_GATEWAY,
                "Bad gateway
",
            );
        };
        let timeout = match t.route_timeout_seconds {
            0 => upstream::DEFAULT_TIMEOUT,
            n => Duration::from_secs(u64::from(n)),
        };
        self.metrics
            .upstream_requests
            .fetch_add(1, Ordering::Relaxed);
        self.upstream
            .forward(
                req,
                &host,
                port,
                timeout,
                retry,
                self.proxy.as_ref().map(Proxy::geo),
            )
            .await
    }

    async fn not_found(&self, req: &Request<Body>, m: &Manifest, raw_path: &str) -> Response<Body> {
        match m.files.get("/404.html") {
            Some(f) => {
                self.file(req, m, raw_path, "/404.html", f, StatusCode::NOT_FOUND)
                    .await
            }
            None => text(StatusCode::NOT_FOUND, "Not found\n"),
        }
    }

    async fn file(
        &self,
        req: &Request<Body>,
        m: &Manifest,
        raw_path: &str,
        served: &str,
        f: &FileEntry,
        status: StatusCode,
    ) -> Response<Body> {
        let is_html = f.content_type.starts_with("text/html");
        let env = if is_html { m.public_env() } else { None };
        let env_tag = env.map(|e| short_hash(env_js(e).as_bytes()));
        let etag = match &env_tag {
            Some(t) => format!("\"{}-{t}\"", f.hash),
            None => format!("\"{}\"", f.hash),
        };
        let mut h = HeaderMap::new();
        let default_cache = if is_html {
            NO_CACHE
        } else if is_hashed(served) {
            IMMUTABLE
        } else {
            REVALIDATE
        };
        h.insert(
            header::CACHE_CONTROL,
            HeaderValue::from_static(default_cache),
        );
        if let Ok(v) = HeaderValue::from_str(&etag) {
            h.insert(header::ETAG, v);
        }
        let negotiated = env.is_none() && !f.encodings.is_empty();
        if negotiated {
            h.insert(header::VARY, HeaderValue::from_static("Accept-Encoding"));
        }
        if let Ok(v) = HeaderValue::from_str(&f.content_type) {
            h.insert(header::CONTENT_TYPE, v);
        }
        apply_rules(m, raw_path, &mut h);

        if status == StatusCode::OK && if_none_match(req.headers(), &etag) {
            let mut r = empty(StatusCode::NOT_MODIFIED);
            *r.headers_mut() = h;
            return r;
        }
        let mut hash = f.hash.as_str();
        let mut size = f.size;
        if negotiated && let Some(enc) = pick_encoding(req.headers(), f) {
            hash = enc.hash.as_str();
            size = enc.size;
            if let Ok(v) = HeaderValue::from_str(&enc.encoding) {
                h.insert(header::CONTENT_ENCODING, v);
            }
        }
        // HEAD is answered from the manifest, except HTML whose length
        // changes with the injected env.
        let body = if req.method() == Method::HEAD && env.is_none() {
            h.insert(header::CONTENT_LENGTH, HeaderValue::from(size));
            Bytes::new()
        } else {
            let mut bytes = match self.content.blob(hash).await {
                Ok(b) => b,
                Err(e) => return unavailable(&e),
            };
            if env.is_some() {
                bytes = inject_env(&bytes);
            }
            h.insert(header::CONTENT_LENGTH, HeaderValue::from(bytes.len()));
            if req.method() == Method::HEAD {
                Bytes::new()
            } else {
                bytes
            }
        };
        let mut r = Response::new(full(body));
        *r.status_mut() = status;
        *r.headers_mut() = h;
        r
    }
}

fn is_preview(route: &pb::Route) -> bool {
    route.kind == pb::EnvironmentKind::Preview as i32
}

/// The preview's Service, (host, port); port 80 when unset.
fn service_of(t: &pb::ServerTarget) -> Option<(String, u16)> {
    if t.service_host.is_empty() {
        return None;
    }
    let port = u16::try_from(t.service_port)
        .ok()
        .filter(|p| *p != 0)
        .unwrap_or(80);
    Some((t.service_host.clone(), port))
}

fn html(status: StatusCode, retry_after: &'static str, body: String) -> Response<Body> {
    let mut r = Response::new(full(Bytes::from(body)));
    *r.status_mut() = status;
    let h = r.headers_mut();
    h.insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("text/html; charset=utf-8"),
    );
    h.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    h.insert(header::RETRY_AFTER, HeaderValue::from_static(retry_after));
    r
}

fn page(title: &str, refresh: u32, msg: &str) -> String {
    format!(
        "<!doctype html><html><head><meta charset=\"utf-8\"><meta http-equiv=\"refresh\" content=\"{refresh}\">\
<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\"><title>{title}</title>\
<style>body{{font:16px system-ui,sans-serif;max-width:32rem;margin:20vh auto;padding:0 1rem;color:#222}}\
p{{color:#555}}</style></head><body><h1>{title}</h1><p>{msg}</p></body></html>\n"
    )
}

fn escape(s: &str) -> String {
    s.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
}

/// The "Preview queued" page: the install's preview cap is full.
pub fn queued_page(position: u32) -> Response<Body> {
    let pos = if position > 0 {
        format!(" It is number {position} in the queue.")
    } else {
        String::new()
    };
    html(
        StatusCode::SERVICE_UNAVAILABLE,
        "10",
        page(
            "Preview queued",
            10,
            &format!(
                "Every preview slot on this Ployd install is in use. This preview starts as soon as one frees up.{pos} This page refreshes by itself."
            ),
        ),
    )
}

/// The hold queue of this replica is full.
fn busy_page() -> Response<Body> {
    html(
        StatusCode::SERVICE_UNAVAILABLE,
        "5",
        page(
            "Preview starting",
            5,
            "This preview is starting and too many requests are waiting for it. This page refreshes by itself.",
        ),
    )
}

/// The wake did not finish within the wake timeout.
fn starting_page() -> Response<Body> {
    html(
        StatusCode::GATEWAY_TIMEOUT,
        "5",
        page(
            "Preview starting",
            5,
            "This preview is taking longer than usual to start. This page refreshes by itself.",
        ),
    )
}

fn failed_page(msg: &str) -> Response<Body> {
    let detail = if msg.is_empty() {
        String::new()
    } else {
        format!(" ({})", escape(msg))
    };
    html(
        StatusCode::SERVICE_UNAVAILABLE,
        "30",
        page(
            "Preview unavailable",
            30,
            &format!("This preview cannot be started{detail}."),
        ),
    )
}

fn is_read(m: &Method) -> bool {
    *m == Method::GET || *m == Method::HEAD
}

fn method_not_allowed() -> Response<Body> {
    let mut r = text(StatusCode::METHOD_NOT_ALLOWED, "Method not allowed\n");
    r.headers_mut()
        .insert(header::ALLOW, HeaderValue::from_static("GET, HEAD"));
    r
}

fn unavailable(e: &FetchError) -> Response<Body> {
    crate::log(&format!("serving: {e}"));
    let mut r = text(
        StatusCode::SERVICE_UNAVAILABLE,
        "This app is temporarily unavailable.\n",
    );
    r.headers_mut()
        .insert(header::RETRY_AFTER, HeaderValue::from_static("5"));
    r
}

/// Shared caches must not keep a protected preview's responses.
fn privatize(h: &mut HeaderMap) {
    if let Some(cc) = h.get(header::CACHE_CONTROL).and_then(|v| v.to_str().ok())
        && let Some(rest) = cc.strip_prefix("public")
        && let Ok(v) = HeaderValue::from_str(&format!("private{rest}"))
    {
        h.insert(header::CACHE_CONTROL, v);
    }
}

/// A Location that stays on this host: control characters (browsers drop
/// tabs and newlines) are removed and leading slashes and backslashes
/// collapse to one, so it can never read as `//host`.
fn local_location(s: &str) -> String {
    let clean: String = s.chars().filter(|c| !c.is_control()).collect();
    match clean.strip_prefix(['/', '\\']) {
        Some(rest) => format!("/{}", rest.trim_start_matches(['/', '\\'])),
        None => clean,
    }
}

/// Whether `path` names a content-hashed (immutable) asset: under the
/// build-asset directories, or with a hash-like segment in the file name
/// (`app.3f9a1c7e.js`, `index-DiewCmv4.css`).
fn is_hashed(path: &str) -> bool {
    if path.starts_with("/assets/") || path.starts_with("/_next/static/") {
        return true;
    }
    let name = path.rsplit('/').next().unwrap_or("");
    name.split(['.', '-', '_']).any(|seg| {
        seg.len() >= 8
            && seg.bytes().all(|b| b.is_ascii_alphanumeric())
            && seg.bytes().any(|b| b.is_ascii_digit())
            && seg.bytes().any(|b| b.is_ascii_alphabetic())
    })
}

fn has_extension(path: &str) -> bool {
    path.rsplit('/')
        .next()
        .is_some_and(|last| last.contains('.'))
}

fn lookup<'a>(m: &'a Manifest, path: &str) -> Option<&'a FileEntry> {
    if let Some(f) = m.files.get(path) {
        return Some(f);
    }
    if path.ends_with('/') {
        return m.files.get(&format!("{path}index.html"));
    }
    if !has_extension(path) {
        return m.files.get(&format!("{path}/index.html"));
    }
    None
}

/// Header rules whose pattern matches; later entries win.
fn apply_rules(m: &Manifest, path: &str, h: &mut HeaderMap) {
    for rule in &m.headers {
        if match_pattern(&rule.source, path).is_none() {
            continue;
        }
        for (k, v) in &rule.headers {
            if let (Ok(k), Ok(v)) = (
                HeaderName::from_bytes(k.as_bytes()),
                HeaderValue::from_str(v),
            ) {
                h.insert(k, v);
            }
        }
    }
}

fn if_none_match(h: &HeaderMap, etag: &str) -> bool {
    h.get_all(header::IF_NONE_MATCH)
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(','))
        .map(str::trim)
        .any(|t| t == "*" || t.trim_start_matches("W/") == etag)
}

/// The best precompressed variant the client accepts: highest q, then br,
/// zstd, gzip. None means identity.
fn pick_encoding<'a>(h: &HeaderMap, f: &'a FileEntry) -> Option<&'a crate::manifest::Encoding> {
    let mut accepted: Vec<(String, f32)> = Vec::new();
    for v in h
        .get_all(header::ACCEPT_ENCODING)
        .iter()
        .filter_map(|v| v.to_str().ok())
    {
        for item in v.split(',') {
            let mut parts = item.split(';');
            let name = parts.next().unwrap_or("").trim().to_ascii_lowercase();
            let mut q = 1.0;
            for p in parts {
                if let Some(qv) = p.trim().strip_prefix("q=") {
                    q = qv.trim().parse().unwrap_or(0.0);
                }
            }
            if !name.is_empty() {
                accepted.push((name, q));
            }
        }
    }
    let q_of = |enc: &str| {
        accepted
            .iter()
            .find(|(n, _)| n == enc)
            .or_else(|| accepted.iter().find(|(n, _)| n == "*"))
            .map_or(0.0, |(_, q)| *q)
    };
    let rank = |e: &str| match e {
        "br" => 3,
        "zstd" => 2,
        "gzip" => 1,
        _ => 0,
    };
    f.encodings
        .iter()
        .filter(|e| rank(&e.encoding) > 0 && q_of(&e.encoding) > 0.0)
        .max_by(|a, b| {
            q_of(&a.encoding)
                .total_cmp(&q_of(&b.encoding))
                .then(rank(&a.encoding).cmp(&rank(&b.encoding)))
        })
}

fn query_pairs(q: &str) -> HashMap<String, String> {
    q.split('&')
        .filter_map(|kv| {
            let (k, v) = kv.split_once('=').unwrap_or((kv, ""));
            let dec = |s: &str| {
                percent_decode_str(&s.replace('+', " "))
                    .decode_utf8_lossy()
                    .into_owned()
            };
            (!k.is_empty()).then(|| (dec(k), dec(v)))
        })
        .collect()
}

fn short_hash(b: &[u8]) -> String {
    blake3::hash(b).to_hex()[..16].to_owned()
}

/// `/__ployd/env.js`: the runtime-public env as `window.__PLOYD_ENV__`.
/// `<` is escaped so the JSON can never close a script element.
pub fn env_js(env: &std::collections::BTreeMap<String, String>) -> String {
    let json = serde_json::to_string(env)
        .unwrap_or_else(|_| "{}".into())
        .replace('<', "\\u003c");
    format!("window.__PLOYD_ENV__ = Object.freeze({json});\n")
}

pub const ENV_TAG: &str = "<script src=\"/__ployd/env.js\"></script>";

/// Adds the env.js script tag to an HTML document: right after `<head ...>`,
/// else before the first `<script`, else at the start, so it runs before
/// the app's own scripts.
pub fn inject_env(html: &[u8]) -> Bytes {
    let lower = html.to_ascii_lowercase();
    let find = |needle: &[u8]| lower.windows(needle.len()).position(|w| w == needle);
    let at = find(b"<head")
        .and_then(|i| {
            // `<head>` or `<head ...>`, not `<header>`.
            let next = *lower.get(i + 5)?;
            (next == b'>' || next.is_ascii_whitespace())
                .then(|| {
                    lower[i..]
                        .iter()
                        .position(|&c| c == b'>')
                        .map(|j| i + j + 1)
                })
                .flatten()
        })
        .or_else(|| find(b"<script"))
        .unwrap_or(0);
    let mut out = Vec::with_capacity(html.len() + ENV_TAG.len());
    out.extend_from_slice(&html[..at]);
    out.extend_from_slice(ENV_TAG.as_bytes());
    out.extend_from_slice(&html[at..]);
    Bytes::from(out)
}

/// The static mount of a server target serving `path`: the longest
/// directory prefix (ending in `/`) or an exact file.
pub(crate) fn static_mount<'a>(t: &'a pb::ServerTarget, path: &str) -> Option<&'a pb::StaticMount> {
    t.static_mounts
        .iter()
        .filter(|m| {
            if m.path_prefix.ends_with('/') {
                path.starts_with(&m.path_prefix)
            } else {
                path == m.path_prefix
            }
        })
        .max_by_key(|m| m.path_prefix.len())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn injection_points() {
        assert_eq!(
            inject_env(b"<html><head><title>x</title></head></html>"),
            format!("<html><head>{ENV_TAG}<title>x</title></head></html>")
        );
        assert_eq!(
            inject_env(b"<HEAD lang=en><x>"),
            format!("<HEAD lang=en>{ENV_TAG}<x>")
        );
        assert_eq!(
            inject_env(b"<header></header><script src=a.js>"),
            format!("<header></header>{ENV_TAG}<script src=a.js>")
        );
        assert_eq!(inject_env(b"hi"), format!("{ENV_TAG}hi"));
    }

    #[test]
    fn locations_stay_local() {
        assert_eq!(local_location("/\t/evil.com"), "/evil.com");
        assert_eq!(local_location("//evil.com"), "/evil.com");
        assert_eq!(local_location("/\\evil.com"), "/evil.com");
        assert_eq!(local_location("/a/b?x=//y"), "/a/b?x=//y");
        assert_eq!(
            local_location("https://ok.example/x"),
            "https://ok.example/x"
        );
    }

    #[test]
    fn hashed_names() {
        assert!(is_hashed("/assets/anything.js"));
        assert!(is_hashed("/_next/static/chunks/a.js"));
        assert!(is_hashed("/static/main.3f9a1c7e.js"));
        assert!(is_hashed("/x/index-DiewCmv4.css"));
        assert!(!is_hashed("/secret.pdf"));
        assert!(!is_hashed("/config.json"));
        assert!(!is_hashed("/robots.txt"));
    }

    #[test]
    fn env_js_escapes() {
        let mut env = std::collections::BTreeMap::new();
        env.insert("A".to_owned(), "</script><b>".to_owned());
        let js = env_js(&env);
        assert!(!js.contains("</script>"));
        assert!(js.starts_with("window.__PLOYD_ENV__ = Object.freeze({\"A\""));
    }
}
