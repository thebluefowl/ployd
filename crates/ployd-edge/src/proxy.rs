// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Proxy rewrites to external URLs. Every connection goes through the
//! outbound guard (`crates/egress`): the target is resolved and checked
//! before the request, and the connector checks again and pins the address
//! it connects to, so a rewrite can never reach a private, link-local,
//! loopback, metadata or cluster address. Redirects from the target are
//! passed to the browser, never followed here.

use std::time::Duration;

use bytes::Bytes;
use http::header::{self, HeaderMap, HeaderName, HeaderValue};
use http::{Request, Response, StatusCode, Uri};
use http_body_util::BodyExt;
use hyper_util::client::legacy::Client;
use hyper_util::rt::TokioExecutor;
use ployd_egress::{Guard, GuardedConnector};

use crate::geo::Geo;
use crate::serve::{Body, BoxError, text};

type Connector = hyper_rustls::HttpsConnector<GuardedConnector>;

pub struct Proxy {
    guard: Guard,
    client: Client<Connector, Body>,
    timeout: Duration,
    geo: Geo,
}

const HOP_BY_HOP: [&str; 8] = [
    "connection",
    "keep-alive",
    "proxy-authenticate",
    "proxy-authorization",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
];

pub(crate) fn strip_hop_by_hop(h: &mut HeaderMap) {
    // Headers named in Connection are hop-by-hop too.
    let named: Vec<HeaderName> = h
        .get_all(header::CONNECTION)
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(','))
        .filter_map(|n| HeaderName::from_bytes(n.trim().as_bytes()).ok())
        .collect();
    for n in named {
        h.remove(n);
    }
    for n in HOP_BY_HOP {
        h.remove(n);
    }
}

impl Proxy {
    pub fn new(guard: Guard, timeout: Duration) -> std::io::Result<Self> {
        let https = hyper_rustls::HttpsConnectorBuilder::new()
            .with_native_roots()?
            .https_or_http()
            .enable_http1()
            .wrap_connector(GuardedConnector::new(guard.clone()));
        let client = Client::builder(TokioExecutor::new())
            .pool_idle_timeout(Duration::from_secs(30))
            .build(https);
        Ok(Proxy {
            guard,
            client,
            timeout,
            geo: Geo::none(),
        })
    }

    /// Sets the client's country on forwarded requests (crate::geo).
    pub fn with_geo(mut self, geo: Geo) -> Self {
        self.geo = geo;
        self
    }

    /// The GeoIP lookup, also used for the wake proxy's upstream requests.
    pub fn geo(&self) -> &Geo {
        &self.geo
    }

    /// Sends `req` to `target` (an absolute http(s) URL, query included).
    pub async fn forward(&self, mut req: Request<Body>, target: &str) -> Response<Body> {
        if let Err(e) = self.guard.check_url(target).await {
            return match e.denied() {
                Some(d) => {
                    crate::log(&format!("proxy rewrite refused: {d}"));
                    refused()
                }
                None => text(StatusCode::BAD_GATEWAY, "Bad gateway\n"),
            };
        }
        let Ok(uri) = target.parse::<Uri>() else {
            return text(StatusCode::BAD_GATEWAY, "Bad gateway\n");
        };
        let incoming_host = req.headers().get(header::HOST).cloned();
        let headers = req.headers_mut();
        strip_hop_by_hop(headers);
        headers.remove(header::HOST);
        if let Some(c) = headers.get(header::COOKIE).and_then(|v| v.to_str().ok()) {
            let rest = crate::access::strip_cookie(c);
            if rest.is_empty() {
                headers.remove(header::COOKIE);
            } else if let Ok(v) = HeaderValue::from_str(&rest) {
                headers.insert(header::COOKIE, v);
            }
        }
        if let Some(h) = incoming_host {
            headers.insert("x-forwarded-host", h);
        }
        self.geo.apply(headers);
        *req.uri_mut() = uri;
        *req.version_mut() = http::Version::HTTP_11;
        match tokio::time::timeout(self.timeout, self.client.request(req)).await {
            Err(_) => text(StatusCode::GATEWAY_TIMEOUT, "Gateway timeout\n"),
            Ok(Err(e)) => {
                if is_denied(&e) {
                    refused()
                } else {
                    crate::log(&format!("proxy rewrite to {target}: {e}"));
                    text(StatusCode::BAD_GATEWAY, "Bad gateway\n")
                }
            }
            Ok(Ok(resp)) => {
                let (mut parts, body) = resp.into_parts();
                strip_hop_by_hop(&mut parts.headers);
                let body: Body = body.map_err(|e| -> BoxError { Box::new(e) }).boxed();
                Response::from_parts(parts, body)
            }
        }
    }
}

fn refused() -> Response<Body> {
    let mut r = text(
        StatusCode::BAD_GATEWAY,
        "Bad gateway: the rewrite target is not allowed\n",
    );
    r.headers_mut()
        .insert("x-ployd-error", HeaderValue::from_static("egress-refused"));
    r
}

fn is_denied(e: &(dyn std::error::Error + 'static)) -> bool {
    let mut cur: Option<&(dyn std::error::Error + 'static)> = Some(e);
    while let Some(err) = cur {
        if let Some(eg) = err.downcast_ref::<ployd_egress::Error>()
            && eg.denied().is_some()
        {
            return true;
        }
        cur = err.source();
    }
    false
}

/// Used by the request handler to build a body from bytes.
pub fn full(b: Bytes) -> Body {
    http_body_util::Full::new(b)
        .map_err(|e| -> BoxError { match e {} })
        .boxed()
}
