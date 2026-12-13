// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//! Prometheus counters, written by hand in the text exposition format (a
//! handful of atomics does not need a metrics library).

use std::fmt::Write;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

/// Upper bounds (seconds) of the request duration histogram.
pub const BUCKETS: [f64; 10] = [
    0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.5, 2.5,
];

#[derive(Default)]
pub struct Metrics {
    /// Responses by status class: 1xx..5xx.
    pub responses: [AtomicU64; 5],
    pub duration_buckets: [AtomicU64; BUCKETS.len()],
    pub duration_count: AtomicU64,
    pub duration_sum_micros: AtomicU64,
    pub cache_memory: AtomicU64,
    pub cache_disk: AtomicU64,
    pub cache_store: AtomicU64,
    pub store_errors: AtomicU64,
    pub proxied: AtomicU64,
    pub proxy_refused: AtomicU64,
    pub route_revision: AtomicU64,
    pub routes: AtomicU64,
    pub control_connected: AtomicBool,
    pub control_connects: AtomicU64,
    pub route_updates: AtomicU64,
    pub ready: AtomicBool,
    /// Wake proxy (WP-14).
    pub wakes_sent: AtomicU64,
    pub wake_held: AtomicU64,
    pub wake_queue_full: AtomicU64,
    pub wake_timeouts: AtomicU64,
    pub upstream_requests: AtomicU64,
}

impl Metrics {
    pub fn observe(&self, status: u16, secs: f64) {
        let class = (status / 100).clamp(1, 5) as usize - 1;
        self.responses[class].fetch_add(1, Ordering::Relaxed);
        for (i, b) in BUCKETS.iter().enumerate() {
            if secs <= *b {
                self.duration_buckets[i].fetch_add(1, Ordering::Relaxed);
            }
        }
        self.duration_count.fetch_add(1, Ordering::Relaxed);
        self.duration_sum_micros
            .fetch_add((secs * 1e6) as u64, Ordering::Relaxed);
    }

    pub fn render(&self) -> String {
        let g = |a: &AtomicU64| a.load(Ordering::Relaxed);
        let mut s = String::new();
        let _ = writeln!(
            s,
            "# HELP ployd_edge_responses_total Responses by status class.\n# TYPE ployd_edge_responses_total counter"
        );
        for (i, c) in self.responses.iter().enumerate() {
            let _ = writeln!(
                s,
                "ployd_edge_responses_total{{code=\"{}xx\"}} {}",
                i + 1,
                g(c)
            );
        }
        let _ = writeln!(
            s,
            "# HELP ployd_edge_request_duration_seconds Time to answer a request (proxied requests included).\n# TYPE ployd_edge_request_duration_seconds histogram"
        );
        for (i, b) in BUCKETS.iter().enumerate() {
            let _ = writeln!(
                s,
                "ployd_edge_request_duration_seconds_bucket{{le=\"{b}\"}} {}",
                g(&self.duration_buckets[i])
            );
        }
        let count = g(&self.duration_count);
        let _ = writeln!(
            s,
            "ployd_edge_request_duration_seconds_bucket{{le=\"+Inf\"}} {count}"
        );
        let _ = writeln!(
            s,
            "ployd_edge_request_duration_seconds_sum {}",
            g(&self.duration_sum_micros) as f64 / 1e6
        );
        let _ = writeln!(s, "ployd_edge_request_duration_seconds_count {count}");
        let _ = writeln!(
            s,
            "# HELP ployd_edge_blob_reads_total Blob reads by where they were found.\n# TYPE ployd_edge_blob_reads_total counter"
        );
        for (src, c) in [
            ("memory", &self.cache_memory),
            ("disk", &self.cache_disk),
            ("store", &self.cache_store),
        ] {
            let _ = writeln!(
                s,
                "ployd_edge_blob_reads_total{{source=\"{src}\"}} {}",
                g(c)
            );
        }
        let counters = [
            (
                "ployd_edge_store_errors_total",
                "Object store reads that failed (not counting not-found).",
                &self.store_errors,
            ),
            (
                "ployd_edge_proxied_total",
                "Requests proxied to an external URL by a rewrite.",
                &self.proxied,
            ),
            (
                "ployd_edge_proxy_refused_total",
                "Proxy rewrites the outbound guard refused.",
                &self.proxy_refused,
            ),
            (
                "ployd_edge_control_connects_total",
                "Control streams opened to ployd-api.",
                &self.control_connects,
            ),
            (
                "ployd_edge_route_updates_total",
                "Route snapshots and updates applied.",
                &self.route_updates,
            ),
            (
                "ployd_edge_wakes_total",
                "Wake messages sent to ployd-api for sleeping previews.",
                &self.wakes_sent,
            ),
            (
                "ployd_edge_wake_queue_full_total",
                "Requests for a sleeping preview refused because the hold queue was full.",
                &self.wake_queue_full,
            ),
            (
                "ployd_edge_wake_timeouts_total",
                "Wakes that did not finish within the wake timeout.",
                &self.wake_timeouts,
            ),
            (
                "ployd_edge_upstream_requests_total",
                "Requests forwarded to a server-app preview.",
                &self.upstream_requests,
            ),
        ];
        for (name, help, c) in counters {
            let _ = writeln!(
                s,
                "# HELP {name} {help}\n# TYPE {name} counter\n{name} {}",
                g(c)
            );
        }
        let gauges = [
            (
                "ployd_edge_route_revision",
                "Revision of the route map in use.",
                g(&self.route_revision),
            ),
            (
                "ployd_edge_routes",
                "Hostnames in the route map.",
                g(&self.routes),
            ),
            (
                "ployd_edge_control_connected",
                "1 while the control stream to ployd-api is up.",
                u64::from(self.control_connected.load(Ordering::Relaxed)),
            ),
            (
                "ployd_edge_ready",
                "1 once a route map is loaded.",
                u64::from(self.ready.load(Ordering::Relaxed)),
            ),
            (
                "ployd_edge_wake_held_requests",
                "Requests held while a preview wakes.",
                g(&self.wake_held),
            ),
        ];
        for (name, help, v) in gauges {
            let _ = writeln!(s, "# HELP {name} {help}\n# TYPE {name} gauge\n{name} {v}");
        }
        s
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn renders_histogram() {
        let m = Metrics::default();
        m.observe(200, 0.002);
        m.observe(404, 1.0);
        let out = m.render();
        assert!(out.contains("ployd_edge_responses_total{code=\"2xx\"} 1"));
        assert!(out.contains("ployd_edge_responses_total{code=\"4xx\"} 1"));
        assert!(out.contains("ployd_edge_request_duration_seconds_bucket{le=\"0.0025\"} 1"));
        assert!(out.contains("ployd_edge_request_duration_seconds_count 2"));
    }
}
