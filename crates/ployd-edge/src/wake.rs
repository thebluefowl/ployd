// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! The wake proxy's bookkeeping (WP-14): requests for a sleeping server-app
//! preview are held while ONE `Wake` per environment is in flight to
//! ployd-api (single-flight), and all of them are released together when
//! the preview is ready, queued for a cap slot, cannot be woken, or the wake
//! timeout passes.
//!
//! A flight ends when the first of these says so:
//! - a `WakeResult` (RUNNING: ready; QUEUED: the cap is full; FAILED);
//! - the route map (a `RouteUpdate` with state RUNNING or QUEUED);
//! - the preview's Service accepting a TCP connection: a ClusterIP Service
//!   refuses connections until one of its pods passes readiness, so this
//!   releases requests as soon as a pod is ready instead of waiting for the
//!   operator, Postgres and the control stream to say so.
//!
//! The number of held requests is bounded per replica (`PLOYD_EDGE_WAKE_QUEUE`,
//! default 1000); a request over the bound is answered at once.

use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use pb::session_request;
use ployd_proto::edge::v1 as pb;
use tokio::sync::{mpsc, watch};

use crate::metrics::Metrics;
use crate::routes::{RouteTable, Routes};

/// Default bound on requests held per replica.
pub const DEFAULT_QUEUE: usize = 1000;
/// Default wake timeout (`EdgeSettings.wake_timeout_seconds`).
pub const DEFAULT_TIMEOUT: Duration = Duration::from_secs(30);
/// How often a flight tries the preview's Service.
const PROBE_EVERY: Duration = Duration::from_millis(200);
const PROBE_TIMEOUT: Duration = Duration::from_millis(500);
/// After a flight ends ready, requests go straight to the preview for this
/// long even while the route map still says it sleeps (the RUNNING update
/// may trail the probe by a second or two): no second Wake for them.
const AWAKE_GRACE: Duration = Duration::from_secs(30);
/// After a wake FAILED, requests get the same answer for this long instead
/// of each starting a new Wake.
const FAIL_MEMORY: Duration = Duration::from_secs(5);

/// How a flight ended.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Outcome {
    /// Forward the held requests.
    Ready,
    /// The preview cap is full: serve the queued page (1-based position, 0
    /// when unknown).
    Queued(u32),
    /// Cannot be woken; the message is ployd-api's.
    Failed(String),
}

/// The preview a request is for.
#[derive(Clone, Debug)]
pub struct Target {
    pub environment_id: String,
    pub hostname: String,
    /// The preview's Service (host, port), probed while waiting.
    pub service: Option<(String, u16)>,
}

struct Flight {
    request_id: String,
    hostname: String,
    started: Instant,
    done: watch::Sender<Option<Outcome>>,
}

struct Inner {
    flights: Mutex<HashMap<String, Flight>>,
    awake: Mutex<HashMap<String, Instant>>,
    failed: Mutex<HashMap<String, (Instant, String)>>,
    tx: Mutex<Option<mpsc::Sender<pb::SessionRequest>>>,
    held: AtomicUsize,
    limit: AtomicUsize,
    seq: AtomicU64,
    metrics: Arc<Metrics>,
}

/// Single-flight wakes and the bounded hold queue of one replica.
#[derive(Clone)]
pub struct Waker {
    inner: Arc<Inner>,
}

/// A slot in the hold queue, given back on drop.
pub struct Held {
    inner: Arc<Inner>,
}

impl Drop for Held {
    fn drop(&mut self) {
        self.inner.held.fetch_sub(1, Ordering::Relaxed);
        self.inner.metrics.wake_held.fetch_sub(1, Ordering::Relaxed);
    }
}

impl Waker {
    pub fn new(limit: usize, metrics: Arc<Metrics>) -> Self {
        Waker {
            inner: Arc::new(Inner {
                flights: Mutex::new(HashMap::new()),
                awake: Mutex::new(HashMap::new()),
                failed: Mutex::new(HashMap::new()),
                tx: Mutex::new(None),
                held: AtomicUsize::new(0),
                limit: AtomicUsize::new(limit),
                seq: AtomicU64::new(0),
                metrics,
            }),
        }
    }

    /// The bound on held requests.
    pub fn limit(&self) -> usize {
        self.inner.limit.load(Ordering::Relaxed)
    }

    /// Changes the bound (configuration).
    pub fn set_limit(&self, limit: usize) {
        self.inner.limit.store(limit, Ordering::Relaxed);
    }

    /// Requests held now.
    pub fn held(&self) -> usize {
        self.inner.held.load(Ordering::Relaxed)
    }

    /// Takes a slot in the hold queue, or `None` when it is full.
    pub fn hold(&self) -> Option<Held> {
        let i = &self.inner;
        if i.held.fetch_add(1, Ordering::AcqRel) >= i.limit.load(Ordering::Relaxed) {
            i.held.fetch_sub(1, Ordering::AcqRel);
            i.metrics.wake_queue_full.fetch_add(1, Ordering::Relaxed);
            return None;
        }
        i.metrics.wake_held.fetch_add(1, Ordering::Relaxed);
        Some(Held {
            inner: Arc::clone(i),
        })
    }

    /// Whether a flight for `env` ended ready in the last few seconds.
    pub fn recently_awake(&self, env: &str) -> bool {
        let mut a = self.inner.awake.lock().unwrap();
        match a.get(env) {
            Some(t) if t.elapsed() < AWAKE_GRACE => true,
            Some(_) => {
                a.remove(env);
                false
            }
            None => false,
        }
    }

    /// Joins the flight for the target's environment, starting one (and
    /// sending its Wake) when there is none, or only one older than
    /// `timeout`. The receiver gets the outcome; its sender is dropped
    /// without one when the flight times out.
    pub fn join(
        &self,
        routes: &Arc<Routes>,
        target: &Target,
        timeout: Duration,
    ) -> watch::Receiver<Option<Outcome>> {
        if self.recently_awake(&target.environment_id) {
            return watch::channel(Some(Outcome::Ready)).1;
        }
        let i = &self.inner;
        {
            let mut failed = i.failed.lock().unwrap();
            match failed.get(&target.environment_id) {
                Some((t, msg)) if t.elapsed() < FAIL_MEMORY => {
                    return watch::channel(Some(Outcome::Failed(msg.clone()))).1;
                }
                Some(_) => {
                    failed.remove(&target.environment_id);
                }
                None => {}
            }
        }
        let (request_id, rx) = {
            let mut flights = i.flights.lock().unwrap();
            if let Some(f) = flights.get(&target.environment_id)
                && f.started.elapsed() < timeout
            {
                return f.done.subscribe();
            }
            let request_id = format!(
                "{}-{}",
                target.environment_id,
                i.seq.fetch_add(1, Ordering::Relaxed) + 1
            );
            let (done, rx) = watch::channel(None);
            flights.insert(
                target.environment_id.clone(),
                Flight {
                    request_id: request_id.clone(),
                    hostname: target.hostname.clone(),
                    started: Instant::now(),
                    done,
                },
            );
            (request_id, rx)
        };
        self.send_wake(&target.environment_id, &target.hostname, &request_id);
        tokio::spawn(watch_flight(
            self.clone(),
            Arc::clone(routes),
            target.clone(),
            request_id,
            timeout,
        ));
        rx
    }

    fn send_wake(&self, env: &str, host: &str, request_id: &str) {
        let Some(tx) = self.inner.tx.lock().unwrap().clone() else {
            // Sent when the control stream (re)connects.
            return;
        };
        let msg = pb::SessionRequest {
            msg: Some(session_request::Msg::Wake(pb::Wake {
                environment_id: env.to_owned(),
                hostname: host.to_owned(),
                request_id: request_id.to_owned(),
            })),
        };
        let metrics = Arc::clone(&self.inner.metrics);
        tokio::spawn(async move {
            if tx.send(msg).await.is_ok() {
                metrics.wakes_sent.fetch_add(1, Ordering::Relaxed);
            }
        });
    }

    /// The control stream is up: Wakes go through `tx`; flights still
    /// waiting send theirs (again) now, since ployd-api may never have got
    /// them.
    pub fn connected(&self, tx: mpsc::Sender<pb::SessionRequest>) {
        *self.inner.tx.lock().unwrap() = Some(tx);
        let pending: Vec<(String, String, String)> = self
            .inner
            .flights
            .lock()
            .unwrap()
            .iter()
            .map(|(env, f)| (env.clone(), f.hostname.clone(), f.request_id.clone()))
            .collect();
        for (env, host, rid) in pending {
            self.send_wake(&env, &host, &rid);
        }
    }

    /// The control stream is down.
    pub fn disconnected(&self) {
        *self.inner.tx.lock().unwrap() = None;
    }

    /// Applies a WakeResult from ployd-api.
    pub fn result(&self, r: &pb::WakeResult) {
        let outcome = match pb::WakeOutcome::try_from(r.outcome) {
            Ok(pb::WakeOutcome::Running) => Outcome::Ready,
            Ok(pb::WakeOutcome::Queued) => Outcome::Queued(r.queue_position),
            Ok(pb::WakeOutcome::Failed) => Outcome::Failed(r.message.clone()),
            // WAKING: keep holding until the route map or the probe says
            // it is up.
            _ => return,
        };
        self.resolve(&r.environment_id, Some(&r.request_id), outcome);
    }

    /// Ends the flight of `env` (only the one `request_id` names, when
    /// given and not empty).
    fn resolve(&self, env: &str, request_id: Option<&str>, outcome: Outcome) {
        let f = {
            let mut flights = self.inner.flights.lock().unwrap();
            match flights.get(env) {
                Some(f) if request_id.is_none_or(|r| r.is_empty() || r == f.request_id) => {
                    flights.remove(env)
                }
                _ => None,
            }
        };
        let Some(f) = f else { return };
        if outcome == Outcome::Ready {
            self.inner
                .awake
                .lock()
                .unwrap()
                .insert(env.to_owned(), Instant::now());
        }
        if let Outcome::Failed(msg) = &outcome {
            self.inner
                .failed
                .lock()
                .unwrap()
                .insert(env.to_owned(), (Instant::now(), msg.clone()));
        }
        f.done.send_replace(Some(outcome));
    }

    /// Drops a flight that timed out, if it is still that one.
    fn expire(&self, env: &str, request_id: &str) {
        let mut flights = self.inner.flights.lock().unwrap();
        if flights.get(env).is_some_and(|f| f.request_id == request_id) {
            flights.remove(env);
            self.inner
                .metrics
                .wake_timeouts
                .fetch_add(1, Ordering::Relaxed);
        }
    }

    fn in_flight(&self, env: &str, request_id: &str) -> bool {
        self.inner
            .flights
            .lock()
            .unwrap()
            .get(env)
            .is_some_and(|f| f.request_id == request_id)
    }
}

/// What the route map says about a held preview, if it ends the wait.
fn route_outcome(table: &RouteTable, t: &Target) -> Option<Outcome> {
    let route = table.get(&t.hostname)?;
    if route.environment_id != t.environment_id {
        return None;
    }
    let Some(pb::route::Target::Server(s)) = &route.target else {
        return None;
    };
    match pb::ServerState::try_from(s.state) {
        Ok(pb::ServerState::Running) => Some(Outcome::Ready),
        Ok(pb::ServerState::Queued) => Some(Outcome::Queued(0)),
        _ => None,
    }
}

async fn probe(service: &(String, u16)) -> bool {
    matches!(
        tokio::time::timeout(
            PROBE_TIMEOUT,
            tokio::net::TcpStream::connect((service.0.as_str(), service.1))
        )
        .await,
        Ok(Ok(_))
    )
}

/// Ends the flight from the route map or the probe, or lets it expire.
async fn watch_flight(
    w: Waker,
    routes: Arc<Routes>,
    t: Target,
    request_id: String,
    timeout: Duration,
) {
    let deadline = tokio::time::Instant::now() + timeout;
    let mut changes = routes.subscribe();
    loop {
        if !w.in_flight(&t.environment_id, &request_id) {
            return;
        }
        if let Some(o) = route_outcome(&routes.current(), &t) {
            w.resolve(&t.environment_id, Some(&request_id), o);
            return;
        }
        if let Some(svc) = &t.service
            && probe(svc).await
        {
            w.resolve(&t.environment_id, Some(&request_id), Outcome::Ready);
            return;
        }
        tokio::select! {
            res = changes.changed() => {
                if res.is_err() {
                    // The route map is gone (shutdown); keep probing.
                    tokio::time::sleep(PROBE_EVERY).await;
                }
            }
            () = tokio::time::sleep(PROBE_EVERY) => {}
            () = tokio::time::sleep_until(deadline) => {
                w.expire(&t.environment_id, &request_id);
                return;
            }
        }
    }
}

/// Waits for a flight's outcome; `None` when it expired without one.
pub async fn outcome(rx: &mut watch::Receiver<Option<Outcome>>) -> Option<Outcome> {
    loop {
        if let Some(o) = rx.borrow_and_update().clone() {
            return Some(o);
        }
        if rx.changed().await.is_err() {
            return rx.borrow().clone();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::routes::RouteTable;

    fn route(state: pb::ServerState) -> pb::Route {
        pb::Route {
            hostname: "p.test".into(),
            environment_id: "env_p".into(),
            kind: pb::EnvironmentKind::Preview as i32,
            target: Some(pb::route::Target::Server(pb::ServerTarget {
                service_host: "p.invalid".into(),
                service_port: 80,
                state: state as i32,
                ..Default::default()
            })),
            ..Default::default()
        }
    }

    fn setup() -> (
        Waker,
        Arc<Routes>,
        Target,
        mpsc::Receiver<pb::SessionRequest>,
    ) {
        let metrics = Arc::new(Metrics::default());
        let routes = Arc::new(Routes::new(Arc::clone(&metrics)));
        routes.install(RouteTable::from_snapshot(pb::RouteSnapshot {
            revision: 1,
            routes: vec![route(pb::ServerState::Sleeping)],
            ..Default::default()
        }));
        let w = Waker::new(10, metrics);
        let (tx, rx) = mpsc::channel(16);
        w.connected(tx);
        let t = Target {
            environment_id: "env_p".into(),
            hostname: "p.test".into(),
            service: None,
        };
        (w, routes, t, rx)
    }

    async fn wake_of(rx: &mut mpsc::Receiver<pb::SessionRequest>) -> pb::Wake {
        match rx.recv().await.and_then(|m| m.msg) {
            Some(session_request::Msg::Wake(w)) => w,
            other => panic!("expected a Wake, got {other:?}"),
        }
    }

    #[tokio::test]
    async fn route_update_to_running_ends_the_flight() {
        let (w, routes, t, mut up) = setup();
        let mut a = w.join(&routes, &t, Duration::from_secs(5));
        let mut b = w.join(&routes, &t, Duration::from_secs(5));
        let wake = wake_of(&mut up).await;
        assert_eq!(
            (wake.environment_id.as_str(), wake.hostname.as_str()),
            ("env_p", "p.test")
        );
        routes.update(pb::RouteUpdate {
            revision: 2,
            hostname: "p.test".into(),
            route: Some(route(pb::ServerState::Running)),
            removed: false,
        });
        assert_eq!(outcome(&mut a).await, Some(Outcome::Ready));
        assert_eq!(outcome(&mut b).await, Some(Outcome::Ready));
        assert!(up.try_recv().is_err(), "a second Wake");
        assert!(w.recently_awake("env_p"));
    }

    #[tokio::test]
    async fn wake_results_end_the_flight() {
        let (w, routes, t, mut up) = setup();
        let mut a = w.join(&routes, &t, Duration::from_secs(5));
        let wake = wake_of(&mut up).await;
        // WAKING keeps holding; a result for another request is ignored.
        w.result(&pb::WakeResult {
            request_id: wake.request_id.clone(),
            environment_id: "env_p".into(),
            outcome: pb::WakeOutcome::Waking as i32,
            ..Default::default()
        });
        w.result(&pb::WakeResult {
            request_id: "someone-else".into(),
            environment_id: "env_p".into(),
            outcome: pb::WakeOutcome::Failed as i32,
            ..Default::default()
        });
        assert!(a.borrow().is_none());
        w.result(&pb::WakeResult {
            request_id: wake.request_id,
            environment_id: "env_p".into(),
            outcome: pb::WakeOutcome::Running as i32,
            ..Default::default()
        });
        assert_eq!(outcome(&mut a).await, Some(Outcome::Ready));
    }

    #[tokio::test]
    async fn a_flight_waiting_when_the_stream_reconnects_sends_its_wake_again() {
        let metrics = Arc::new(Metrics::default());
        let routes = Arc::new(Routes::new(Arc::clone(&metrics)));
        let w = Waker::new(10, metrics);
        let t = Target {
            environment_id: "env_p".into(),
            hostname: "p.test".into(),
            service: None,
        };
        // No stream: nothing to send it on yet.
        let _rx = w.join(&routes, &t, Duration::from_secs(5));
        let (tx, mut up) = mpsc::channel(4);
        w.connected(tx);
        assert_eq!(wake_of(&mut up).await.environment_id, "env_p");
    }

    #[tokio::test]
    async fn a_failed_wake_is_remembered_briefly() {
        let (w, routes, t, mut up) = setup();
        let mut a = w.join(&routes, &t, Duration::from_secs(5));
        let wake = wake_of(&mut up).await;
        w.result(&pb::WakeResult {
            request_id: wake.request_id,
            environment_id: "env_p".into(),
            outcome: pb::WakeOutcome::Failed as i32,
            message: "gone".into(),
            ..Default::default()
        });
        assert_eq!(outcome(&mut a).await, Some(Outcome::Failed("gone".into())));
        let mut b = w.join(&routes, &t, Duration::from_secs(5));
        assert_eq!(outcome(&mut b).await, Some(Outcome::Failed("gone".into())));
        assert!(up.try_recv().is_err(), "a second Wake");
    }

    #[test]
    fn hold_queue_bound() {
        let w = Waker::new(2, Arc::new(Metrics::default()));
        let a = w.hold().unwrap();
        let _b = w.hold().unwrap();
        assert!(w.hold().is_none());
        drop(a);
        assert!(w.hold().is_some());
    }
}
