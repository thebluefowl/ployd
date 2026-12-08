// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;
use std::task::{Context, Poll};

use hyper_util::rt::TokioIo;
use tokio::net::TcpStream;

use crate::guard::{Error, Guard, from_uri};

/// A hyper-util connector (`tower_service::Service<http::Uri>`) whose every
/// connection goes through a [`Guard`]: for
/// `hyper_util::client::legacy::Client::builder(..).build(GuardedConnector::new(guard))`.
/// For https, wrap it in a TLS connector; the TLS layer still sees the
/// original host name for SNI and certificate checks.
///
/// It does not use a proxy: a proxy would resolve the host instead of the
/// guard.
#[derive(Clone, Debug)]
pub struct GuardedConnector {
    guard: Arc<Guard>,
}

impl GuardedConnector {
    pub fn new(guard: Guard) -> Self {
        GuardedConnector {
            guard: Arc::new(guard),
        }
    }

    pub fn guard(&self) -> &Guard {
        &self.guard
    }
}

type Connecting = Pin<Box<dyn Future<Output = Result<TokioIo<TcpStream>, Error>> + Send>>;

impl tower_service::Service<http::Uri> for GuardedConnector {
    type Response = TokioIo<TcpStream>;
    type Error = Error;
    type Future = Connecting;

    fn poll_ready(&mut self, _cx: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, uri: http::Uri) -> Self::Future {
        let guard = Arc::clone(&self.guard);
        Box::pin(async move {
            let (_, host, port) = from_uri(&uri)?;
            let stream = guard.connect(&host, port).await?;
            stream.set_nodelay(true).map_err(Error::Io)?;
            Ok(TokioIo::new(stream))
        })
    }
}
