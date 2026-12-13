// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Forwarding to a server-app preview's in-cluster Service (WP-14). The
//! target comes from the route map ployd-api computes, never from a
//! request, so it does not go through the outbound guard (which refuses
//! cluster addresses by design): the edge is the preview's front door, as
//! the Gateway is for production.

use std::time::{Duration, Instant};

use bytes::Bytes;
use http::header::{self, HeaderValue};
use http::{Method, Request, Response, StatusCode, Uri};
use http_body_util::BodyExt;
use hyper_util::client::legacy::Client;
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::rt::TokioExecutor;

use crate::geo::Geo;
use crate::proxy::{full, strip_hop_by_hop};
use crate::serve::{Body, BoxError, text};

/// Default upstream timeout ([server] route_timeout).
pub const DEFAULT_TIMEOUT: Duration = Duration::from_secs(60);
/// How long a request held for a wake keeps retrying a refused connection
/// (the Service's endpoints can trail the pod's readiness).
const CONNECT_RETRY: Duration = Duration::from_secs(3);
const RETRY_EVERY: Duration = Duration::from_millis(100);

pub struct Upstream {
    client: Client<HttpConnector, Body>,
}

impl Default for Upstream {
    fn default() -> Self {
        Self::new()
    }
}

impl Upstream {
    pub fn new() -> Self {
        let mut http = HttpConnector::new();
        http.set_nodelay(true);
        http.set_connect_timeout(Some(Duration::from_secs(5)));
        let client = Client::builder(TokioExecutor::new())
            .pool_idle_timeout(Duration::from_secs(30))
            .build(http);
        Upstream { client }
    }

    /// Sends `req` to http://host:port with its path and query. A request
    /// with no body that was held for a wake (`retry`) retries a refused
    /// connection for a few seconds.
    pub async fn forward(
        &self,
        req: Request<Body>,
        host: &str,
        port: u16,
        timeout: Duration,
        retry: bool,
        geo: Option<&Geo>,
    ) -> Response<Body> {
        let pq = req
            .uri()
            .path_and_query()
            .map_or("/", |p| p.as_str())
            .to_owned();
        let Ok(uri) = format!("http://{host}:{port}{pq}").parse::<Uri>() else {
            return text(StatusCode::BAD_GATEWAY, "Bad gateway\n");
        };
        let (mut parts, body) = req.into_parts();
        let h = &mut parts.headers;
        strip_hop_by_hop(h);
        if let Some(c) = h.get(header::COOKIE).and_then(|v| v.to_str().ok()) {
            let rest = crate::access::strip_cookie(c);
            if rest.is_empty() {
                h.remove(header::COOKIE);
            } else if let Ok(v) = HeaderValue::from_str(&rest) {
                h.insert(header::COOKIE, v);
            }
        }
        // The app sees its own hostname, as behind the Gateway.
        if let Some(host) = h.get(header::HOST).cloned() {
            h.insert("x-forwarded-host", host);
        }
        if !h.contains_key("x-forwarded-proto") {
            h.insert("x-forwarded-proto", HeaderValue::from_static("https"));
        }
        match geo {
            Some(g) => g.apply(h),
            None => {
                h.remove(crate::geo::COUNTRY_HEADER);
            }
        }
        parts.uri = uri;
        parts.version = http::Version::HTTP_11;
        let replay = retry && matches!(parts.method, Method::GET | Method::HEAD);
        let started = Instant::now();
        let deadline = tokio::time::Instant::now() + timeout;
        let again = (
            parts.method.clone(),
            parts.uri.clone(),
            parts.headers.clone(),
        );
        let mut next = Some(Request::from_parts(parts, body));
        loop {
            let req = next.take().unwrap_or_else(|| {
                let mut r = Request::new(full(Bytes::new()));
                *r.method_mut() = again.0.clone();
                *r.uri_mut() = again.1.clone();
                *r.headers_mut() = again.2.clone();
                r
            });
            match tokio::time::timeout_at(deadline, self.client.request(req)).await {
                Err(_) => {
                    return text(
                        StatusCode::GATEWAY_TIMEOUT,
                        "The preview did not answer in time.\n",
                    );
                }
                Ok(Err(e)) if replay && e.is_connect() && started.elapsed() < CONNECT_RETRY => {
                    tokio::time::sleep(RETRY_EVERY).await;
                }
                Ok(Err(e)) => {
                    crate::log(&format!("preview upstream {host}:{port}: {e}"));
                    return text(StatusCode::BAD_GATEWAY, "The preview did not answer.\n");
                }
                Ok(Ok(resp)) => {
                    let (mut parts, body) = resp.into_parts();
                    strip_hop_by_hop(&mut parts.headers);
                    let body: Body = body.map_err(|e| -> BoxError { Box::new(e) }).boxed();
                    return Response::from_parts(parts, body);
                }
            }
        }
    }
}
