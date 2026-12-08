// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

use std::fmt;
use std::future::Future;
use std::io;
use std::net::{IpAddr, SocketAddr};
use std::pin::Pin;
use std::sync::Arc;

use tokio::net::TcpStream;

use crate::host::parse_host;
use crate::policy::{Denied, Policy, Reason, normalize_host};

/// How many redirects a caller following them should allow by default
/// (the same as `internal/egress`).
pub const DEFAULT_MAX_REDIRECTS: usize = 5;

type Lookup<'a> = Pin<Box<dyn Future<Output = io::Result<Vec<IpAddr>>> + Send + 'a>>;

/// Looks a host name up. [`SystemResolver`] uses the system's resolver;
/// tests pass a fake.
pub trait Resolver: Send + Sync {
    fn lookup<'a>(&'a self, host: &'a str) -> Lookup<'a>;
}

/// The system resolver (getaddrinfo through tokio).
#[derive(Clone, Copy, Debug, Default)]
pub struct SystemResolver;

impl Resolver for SystemResolver {
    fn lookup<'a>(&'a self, host: &'a str) -> Lookup<'a> {
        Box::pin(async move {
            let addrs = tokio::net::lookup_host((host, 0)).await?;
            Ok(addrs.map(|a| a.ip()).collect())
        })
    }
}

/// A refusal, or a failure to resolve or connect.
#[derive(Debug)]
pub enum Error {
    Denied(Denied),
    Io(io::Error),
}

impl Error {
    /// The refusal, when this is one.
    pub fn denied(&self) -> Option<&Denied> {
        match self {
            Error::Denied(d) => Some(d),
            Error::Io(_) => None,
        }
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Denied(d) => d.fmt(f),
            Error::Io(e) => write!(f, "egress: {e}"),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Error::Denied(d) => Some(d),
            Error::Io(e) => Some(e),
        }
    }
}

impl From<Denied> for Error {
    fn from(d: Denied) -> Self {
        Error::Denied(d)
    }
}

/// Applies a [`Policy`] to outbound connections.
#[derive(Clone)]
pub struct Guard {
    pub policy: Policy,
    resolver: Arc<dyn Resolver>,
}

impl fmt::Debug for Guard {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Guard")
            .field("policy", &self.policy)
            .finish_non_exhaustive()
    }
}

impl Guard {
    /// A guard for `policy` with the system resolver.
    pub fn new(policy: Policy) -> Self {
        Self::with_resolver(policy, Arc::new(SystemResolver))
    }

    pub fn with_resolver(policy: Policy, resolver: Arc<dyn Resolver>) -> Self {
        Guard { policy, resolver }
    }

    /// The addresses `host` may be reached at. The host is looked up once and
    /// refused when ANY address is refused, so a caller that connects only
    /// to these addresses cannot be steered elsewhere by a second lookup.
    pub async fn resolve(&self, host: &str) -> Result<Vec<IpAddr>, Error> {
        let allowed = self.policy.host_allowed(host);
        let with_host = |mut d: Denied| {
            d.host = host.to_owned();
            Error::Denied(d)
        };
        if let Some(addr) = parse_host(host)? {
            self.policy.check(addr, allowed).map_err(with_host)?;
            return Ok(vec![addr.to_canonical()]);
        }
        let name = normalize_host(host);
        let addrs = self.resolver.lookup(&name).await.map_err(Error::Io)?;
        if addrs.is_empty() {
            return Err(Denied::new(host, Reason::NoAddresses).into());
        }
        for a in &addrs {
            self.policy.check(*a, allowed).map_err(with_host)?;
        }
        Ok(addrs.into_iter().map(|a| a.to_canonical()).collect())
    }

    /// Resolves and checks `host`, then hands each checked address in turn
    /// to `connect` until one succeeds. `connect` is never given anything
    /// else: this is where the address is pinned.
    pub async fn connect_with<T, F, Fut>(
        &self,
        host: &str,
        port: u16,
        mut connect: F,
    ) -> Result<T, Error>
    where
        F: FnMut(SocketAddr) -> Fut,
        Fut: Future<Output = io::Result<T>>,
    {
        let addrs = self.resolve(host).await?;
        let mut last = None;
        for a in addrs {
            match connect(SocketAddr::new(a, port)).await {
                Ok(c) => return Ok(c),
                Err(e) => last = Some(e),
            }
        }
        Err(last.map_or_else(|| Denied::new(host, Reason::NoAddresses).into(), Error::Io))
    }

    /// A TCP connection to a checked address of `host`.
    pub async fn connect(&self, host: &str, port: u16) -> Result<TcpStream, Error> {
        self.connect_with(host, port, TcpStream::connect).await
    }

    /// Refuses a URL that is not http or https, or whose host is refused.
    pub async fn check_url(&self, url: &str) -> Result<(), Error> {
        let (_, host, _) = split_url(url)?;
        self.resolve(&host).await.map(|_| ())
    }

    /// For code that follows redirects: `hop` is the redirect's number
    /// (1 for the first). Refuses more than `max_redirects` redirects and
    /// checks the target like the first URL.
    pub async fn check_redirect(
        &self,
        hop: usize,
        max_redirects: usize,
        url: &str,
    ) -> Result<(), Error> {
        if hop > max_redirects {
            return Err(Denied::new(url, Reason::RedirectLimit).into());
        }
        self.check_url(url).await
    }
}

/// Splits an http(s) URL into scheme, host and port.
pub(crate) fn split_url(url: &str) -> Result<(String, String, u16), Denied> {
    let scheme = url
        .split_once("://")
        .map(|(s, _)| s.to_ascii_lowercase())
        .unwrap_or_default();
    if scheme != "http" && scheme != "https" {
        return Err(Denied::new(url, Reason::Scheme));
    }
    let uri: http::Uri = url
        .parse()
        .map_err(|_| Denied::new(url, Reason::InvalidHost))?;
    from_uri(&uri)
}

pub(crate) fn from_uri(uri: &http::Uri) -> Result<(String, String, u16), Denied> {
    let scheme = uri.scheme_str().unwrap_or_default().to_ascii_lowercase();
    let default_port = match scheme.as_str() {
        "http" => 80,
        "https" => 443,
        _ => return Err(Denied::new(&uri.to_string(), Reason::Scheme)),
    };
    let host = uri
        .host()
        .ok_or_else(|| Denied::new(&uri.to_string(), Reason::InvalidHost))?;
    Ok((
        scheme,
        host.to_owned(),
        uri.port_u16().unwrap_or(default_port),
    ))
}
