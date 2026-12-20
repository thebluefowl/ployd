// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package metricsq reads the metrics of one environment (WP-20 b): from
// Prometheus (observability lite, full, external) or, with no Prometheus
// (off), the current pod usage from metrics-server. Callers choose a named
// [Series] and a time range; the PromQL is built here from a [Scope] the API
// takes from the database, never from the request, so a caller cannot read
// another environment's series or run a query of their own.
package metricsq

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
)

// Series is one of the fixed set of series an environment offers.
type Series string

// The series. Request, error and latency series come from ployd-edge (they
// exist for what the edge serves: static sites, previews and protected or
// partly static apps); cpu and memory come from the container metrics of the
// environment's pods.
const (
	Requests   Series = "requests"    // requests per second
	Errors     Series = "errors"      // 5xx responses per second
	ErrorRate  Series = "error_rate"  // share of responses that are 5xx, 0..1
	LatencyP50 Series = "latency_p50" // seconds
	LatencyP95 Series = "latency_p95" // seconds
	CPU        Series = "cpu"         // cores in use
	Memory     Series = "memory"      // working set, bytes
)

// All lists the series in display order.
var All = []Series{Requests, Errors, ErrorRate, LatencyP50, LatencyP95, CPU, Memory}

// Valid reports whether s is one of All.
func (s Series) Valid() bool {
	for _, a := range All {
		if a == s {
			return true
		}
	}
	return false
}

// Unit is what a series' values are in.
func (s Series) Unit() string {
	switch s {
	case Requests, Errors:
		return "requests/s"
	case ErrorRate:
		return "ratio"
	case LatencyP50, LatencyP95:
		return "seconds"
	case CPU:
		return "cores"
	case Memory:
		return "bytes"
	}
	return ""
}

// Scope is the environment whose metrics are read.
type Scope struct {
	Namespace, Environment string
}

var (
	envRE = regexp.MustCompile(`^env_[0-9a-z]{26}$`)
	nsRE  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Expr is the PromQL of series for s over a rate window. Every value put
// into the query is checked against a strict pattern first; nothing a caller
// typed ever reaches it.
func Expr(s Scope, series Series, window time.Duration) (string, error) {
	if !envRE.MatchString(s.Environment) || !nsRE.MatchString(s.Namespace) {
		return "", errors.New("metricsq: invalid scope")
	}
	w := fmt.Sprintf("%ds", max(int(window/time.Second), 15))
	edge := fmt.Sprintf(`environment=%q`, s.Environment)
	// The pods of an environment are named after its Deployment (the ID
	// with "_" as "-") plus a hash.
	pods := fmt.Sprintf(`namespace=%q, pod=~%q, container!=""`, s.Namespace, strings.ReplaceAll(s.Environment, "_", "-")+"-.+")
	const resp = "ployd_edge_environment_responses_total"
	const dur = "ployd_edge_environment_request_duration_seconds_bucket"
	switch series {
	case Requests:
		return fmt.Sprintf(`sum(rate(%s{%s}[%s]))`, resp, edge, w), nil
	case Errors:
		return fmt.Sprintf(`sum(rate(%s{%s, code="5xx"}[%s]))`, resp, edge, w), nil
	case ErrorRate:
		return fmt.Sprintf(`sum(rate(%s{%s, code="5xx"}[%s])) / sum(rate(%s{%s}[%s]))`, resp, edge, w, resp, edge, w), nil
	case LatencyP50, LatencyP95:
		q := "0.5"
		if series == LatencyP95 {
			q = "0.95"
		}
		return fmt.Sprintf(`histogram_quantile(%s, sum by (le) (rate(%s{%s}[%s])))`, q, dur, edge, w), nil
	case CPU:
		return fmt.Sprintf(`sum(rate(container_cpu_usage_seconds_total{%s}[%s]))`, pods, w), nil
	case Memory:
		return fmt.Sprintf(`sum(container_memory_working_set_bytes{%s})`, pods), nil
	}
	return "", fmt.Errorf("metricsq: unknown series %q", series)
}

// Point is one sample.
type Point struct {
	At    time.Time
	Value float64
}

// Result is the answer to a query.
type Result struct {
	Points []Point
	// Current: there is no history; Points is the current usage only.
	Current bool
}

// Source reads the series of a Scope.
type Source interface {
	Query(ctx context.Context, s Scope, series Series, start, end time.Time, step time.Duration) (Result, error)
}

// ErrUnsupported means the source cannot answer that series (no Prometheus:
// only cpu and memory, now).
var ErrUnsupported = errors.New("metricsq: series needs Prometheus")

// New returns the Prometheus source when the level is not off and a URL is
// set, else the metrics-server source, else nil (outside a cluster).
func New(level, prometheusURL string, kube kubernetes.Interface, hc *http.Client) Source {
	if level != "off" && prometheusURL != "" {
		if hc == nil {
			hc = &http.Client{Timeout: 30 * time.Second}
		}
		return &Prometheus{URL: strings.TrimRight(prometheusURL, "/"), Client: hc}
	}
	if kube == nil {
		return nil
	}
	return &Kube{Client: kube}
}

// Totals is a team's consumption over a period (WP-22 usage page).
type Totals struct {
	CPUHours       float64
	MemoryGiBHours float64
	Requests       float64
}

// Totaler is a Source that can total a whole team's namespace and
// environments over a period; only Prometheus can (metrics-server has no
// history).
type Totaler interface {
	Totals(ctx context.Context, namespace string, envs []string, window time.Duration) (Totals, error)
}

// TotalExprs are the PromQL of Totals for a team namespace and its
// environments, over the last window: CPU core-hours, memory GiB-hours
// (sampled every 5 minutes) and requests answered by ployd-edge. Like Expr,
// every value is checked first.
func TotalExprs(namespace string, envs []string, window time.Duration) (cpu, mem, req string, err error) {
	if !nsRE.MatchString(namespace) {
		return "", "", "", errors.New("metricsq: invalid scope")
	}
	for _, e := range envs {
		if !envRE.MatchString(e) {
			return "", "", "", errors.New("metricsq: invalid scope")
		}
	}
	w := fmt.Sprintf("%ds", max(int(window/time.Second), 60))
	sel := fmt.Sprintf(`namespace=%q, container!=""`, namespace)
	cpu = fmt.Sprintf(`sum(increase(container_cpu_usage_seconds_total{%s}[%s])) / 3600`, sel, w)
	mem = fmt.Sprintf(`sum_over_time(sum(container_memory_working_set_bytes{%s})[%s:5m]) * 300 / 3600 / 1073741824`, sel, w)
	req = `vector(0)`
	if len(envs) > 0 {
		req = fmt.Sprintf(`sum(increase(ployd_edge_environment_responses_total{environment=~%q}[%s]))`, strings.Join(envs, "|"), w)
	}
	return cpu, mem, req, nil
}
