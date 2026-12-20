// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics is what the edge counts, under the same names (and with the same
// help text) the Rust ployd-edge exposes.
type Metrics struct {
	reg *prometheus.Registry

	// responses by status class 1xx..5xx, resolved once so the hot path
	// does no label lookup.
	responses [5]prometheus.Counter
	duration  prometheus.Histogram
	// per environment (WP-20 b): the series the metrics API and alert rules read.
	// shortcut: series of deleted environments stay until the edge restarts;
	// add a delete on route removal if churn makes that matter.
	envResponses *prometheus.CounterVec
	envDuration  *prometheus.HistogramVec

	cacheMemory, cacheDisk, cacheStore prometheus.Counter
	storeErrors                        prometheus.Counter
	routeUpdates                       prometheus.Counter
	routeRevision, routes              prometheus.Gauge

	proxied, proxyRefused, upstreamRequests prometheus.Counter
	controlConnects                         prometheus.Counter
	wakesSent, wakeQueueFull, wakeTimeouts  prometheus.Counter
	wakeHeld                                prometheus.Gauge

	controlConnected atomic.Bool

	ready atomic.Bool
}

// NewMetrics registers the edge's metrics on a fresh registry.
func NewMetrics() *Metrics {
	m := &Metrics{reg: prometheus.NewRegistry()}
	classes := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ployd_edge_responses_total", Help: "Responses by status class.",
	}, []string{"code"})
	for i := range m.responses {
		m.responses[i] = classes.WithLabelValues(string(rune('1'+i)) + "xx")
	}
	m.duration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "ployd_edge_request_duration_seconds",
		Help:    "Time to answer a request (proxied requests included).",
		Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.5, 2.5},
	})
	m.envResponses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ployd_edge_environment_responses_total", Help: "Responses by environment and status class.",
	}, []string{"environment", "code"})
	m.envDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "ployd_edge_environment_request_duration_seconds",
		Help:    "Time to answer a request, by environment.",
		Buckets: []float64{0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"environment"})
	reads := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ployd_edge_blob_reads_total", Help: "Blob reads by where they were found.",
	}, []string{"source"})
	m.cacheMemory = reads.WithLabelValues("memory")
	m.cacheDisk = reads.WithLabelValues("disk")
	m.cacheStore = reads.WithLabelValues("store")
	m.storeErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "ployd_edge_store_errors_total",
		Help: "Object store reads that failed (not counting not-found).",
	})
	m.routeUpdates = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "ployd_edge_route_updates_total", Help: "Route snapshots and updates applied.",
	})
	m.routeRevision = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "ployd_edge_route_revision", Help: "Revision of the route map in use.",
	})
	m.routes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "ployd_edge_routes", Help: "Hostnames in the route map.",
	})
	counter := func(name, help string) prometheus.Counter {
		return prometheus.NewCounter(prometheus.CounterOpts{Name: name, Help: help})
	}
	m.proxied = counter("ployd_edge_proxied_total", "Requests proxied to an external URL by a rewrite.")
	m.proxyRefused = counter("ployd_edge_proxy_refused_total", "Proxy rewrites the outbound guard refused.")
	m.controlConnects = counter("ployd_edge_control_connects_total", "Control streams opened to ployd-api.")
	m.wakesSent = counter("ployd_edge_wakes_total", "Wake messages sent to ployd-api for sleeping previews.")
	m.wakeQueueFull = counter("ployd_edge_wake_queue_full_total", "Requests for a sleeping preview refused because the hold queue was full.")
	m.wakeTimeouts = counter("ployd_edge_wake_timeouts_total", "Wakes that did not finish within the wake timeout.")
	m.upstreamRequests = counter("ployd_edge_upstream_requests_total", "Requests forwarded to a server-app preview.")
	m.wakeHeld = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "ployd_edge_wake_held_requests", Help: "Requests held while a preview wakes.",
	})
	m.reg.MustRegister(m.proxied, m.proxyRefused, m.controlConnects, m.wakesSent, m.wakeQueueFull,
		m.wakeTimeouts, m.upstreamRequests, m.wakeHeld,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "ployd_edge_control_connected", Help: "1 while the control stream to ployd-api is up.",
		}, func() float64 {
			if m.controlConnected.Load() {
				return 1
			}
			return 0
		}))
	m.reg.MustRegister(classes, m.duration, m.envResponses, m.envDuration, reads, m.storeErrors, m.routeUpdates, m.routeRevision, m.routes,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "ployd_edge_ready", Help: "1 once a route map is loaded.",
		}, func() float64 {
			if m.ready.Load() {
				return 1
			}
			return 0
		}))
	return m
}

// Registry is where the metrics live, for the admin listener.
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

func (m *Metrics) observe(status int, secs float64) {
	class := min(max(status/100, 1), 5) - 1
	m.responses[class].Inc()
	m.duration.Observe(secs)
}

// observeEnv counts a response for an environment (a route without one is
// not counted).
func (m *Metrics) observeEnv(env string, status int, secs float64) {
	if env == "" {
		return
	}
	m.envResponses.WithLabelValues(env, string(rune('0'+min(max(status/100, 1), 5)))+"xx").Inc()
	m.envDuration.WithLabelValues(env).Observe(secs)
}
