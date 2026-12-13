// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Per-environment traffic for the `Traffic` report (`contracts/edge.proto`):
//! requests since the last report and, for server-app previews the edge
//! proxies (WP-14), how many requests are in flight at the end of the
//! window. ployd-api's idle timer never puts a preview to sleep while it has
//! some.

use std::collections::HashMap;
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex};

use ployd_proto::edge::v1 as pb;

#[derive(Default)]
struct Counts {
    requests: u64,
    in_flight: Arc<AtomicU32>,
    /// The last report was not all zero: one more says it went back to 0.
    reported: bool,
}

/// Request and in-flight counts per environment.
#[derive(Default)]
pub struct Traffic {
    envs: Mutex<HashMap<String, Counts>>,
}

/// One request in flight; the count drops when this does (with the
/// response body, so a long download or stream counts until it ends).
pub struct InFlight(Arc<AtomicU32>);

impl Drop for InFlight {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::Relaxed);
    }
}

impl Traffic {
    /// Counts one request for `env`.
    pub fn request(&self, env: &str) {
        self.envs
            .lock()
            .unwrap()
            .entry(env.to_owned())
            .or_default()
            .requests += 1;
    }

    /// Marks a request in flight for `env` until the guard is dropped.
    pub fn start(&self, env: &str) -> InFlight {
        let mut m = self.envs.lock().unwrap();
        let c = m.entry(env.to_owned()).or_default();
        c.in_flight.fetch_add(1, Ordering::Relaxed);
        InFlight(Arc::clone(&c.in_flight))
    }

    /// Requests in flight for `env` now.
    pub fn in_flight(&self, env: &str) -> u32 {
        self.envs
            .lock()
            .unwrap()
            .get(env)
            .map_or(0, |c| c.in_flight.load(Ordering::Relaxed))
    }

    /// The report since the last call: every environment with requests in
    /// the window or requests still in flight, sorted by id, and once more
    /// (all zero) when one has gone quiet, so the control plane sees it
    /// return to 0. Request counts start again from zero; idle environments
    /// are then forgotten.
    pub fn take(&self) -> Vec<pb::EnvironmentTraffic> {
        let mut m = self.envs.lock().unwrap();
        let mut out: Vec<pb::EnvironmentTraffic> = m
            .iter_mut()
            .filter_map(|(id, c)| {
                let requests = std::mem::take(&mut c.requests);
                let open = c.in_flight.load(Ordering::Relaxed);
                let active = requests > 0 || open > 0;
                let report = active || c.reported;
                c.reported = active;
                report.then(|| pb::EnvironmentTraffic {
                    environment_id: id.clone(),
                    requests,
                    open_connections: open,
                })
            })
            .collect();
        // Under the lock no guard can be made, so a zero stays zero.
        m.retain(|_, c| c.reported || c.in_flight.load(Ordering::Relaxed) > 0);
        out.sort_by(|a, b| a.environment_id.cmp(&b.environment_id));
        out
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reports_requests_and_in_flight() {
        let t = Traffic::default();
        t.request("env_a");
        t.request("env_a");
        t.request("env_b");
        let g1 = t.start("env_b");
        let g2 = t.start("env_b");
        let r = t.take();
        assert_eq!(r.len(), 2);
        assert_eq!((r[0].requests, r[0].open_connections), (2, 0));
        assert_eq!((r[1].requests, r[1].open_connections), (1, 2));
        // env_a goes quiet: one zero report, then gone. env_b still has two
        // in flight.
        let r = t.take();
        assert_eq!(r.len(), 2);
        assert_eq!((r[0].requests, r[0].open_connections), (0, 0));
        assert_eq!((r[1].requests, r[1].open_connections), (0, 2));
        drop(g1);
        assert_eq!(t.in_flight("env_b"), 1);
        drop(g2);
        // env_b's return to 0 is reported once.
        let r = t.take();
        assert_eq!(r.len(), 1);
        assert_eq!((r[0].requests, r[0].open_connections), (0, 0));
        assert!(t.take().is_empty());
    }
}
