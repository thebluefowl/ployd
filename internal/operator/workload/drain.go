// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Graceful drain (WP-16). Every node-server image carries the
// @ployd/functions preload (ployd-build, internal/build/image/preload.go),
// which counts the process's pending work (waitUntil tasks and requests in
// progress) and answers it on http://<pod>:InflightPort/__ployd/inflight.
//
// A terminating pod's preStop hook marks it draining, keeps it serving for
// at least the old fixed MinDrainSeconds (while the Gateway drops it from
// its endpoints: a terminating pod is not ready), then polls until nothing
// is pending or the grace period is nearly over; only then does the app get
// SIGTERM. A pod without the listener (an app that never served a request,
// or an image without the preload) stops after MinDrainSeconds, as before.
// Previews only go to sleep once every pod reports zero (InflightProbe).

// Drain defaults.
const (
	// DefaultInflightPort is the preload's listener (PLOYD_INFLIGHT_PORT).
	DefaultInflightPort = 9464
	// InflightPath and DrainPath are the listener's two endpoints.
	InflightPath = "/__ployd/inflight"
	DrainPath    = "/__ployd/drain"
	// MinDrainSeconds is how long a terminating pod keeps serving at least.
	MinDrainSeconds = preStopSeconds
	// drainMarginSeconds is left of the grace period after the preStop
	// hook, for the app's own SIGTERM handling.
	drainMarginSeconds = 3
)

// drainScript is the preStop hook's program, run by the image's own node
// (every node-server image has one). minSeconds and maxSeconds bound the
// wait; the port comes from the container's PLOYD_INFLIGHT_PORT.
func drainScript(minSeconds, maxSeconds int64) string {
	return fmt.Sprintf(`"use strict";
const http = require("node:http");
const env = (process.env.PLOYD_INFLIGHT_PORT || "").trim();
const port = env === "" ? %d : Number(env);
const start = Date.now(), min = start + %d * 1000, max = start + %d * 1000;
const call = (method, path) => new Promise((resolve) => {
  const req = http.request({ host: "127.0.0.1", port, path, method, timeout: 2000 }, (res) => {
    let b = ""; res.on("data", (c) => (b += c));
    res.on("end", () => { try { resolve(JSON.parse(b)); } catch { resolve(null); } });
  });
  req.on("timeout", () => req.destroy());
  req.on("error", () => resolve(null));
  req.end();
});
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
(async () => {
  const off = !(port > 0 && port < 65536);
  if (!off) await call("POST", %q);
  let last = -1;
  for (;;) {
    const now = Date.now();
    if (now >= max) { console.log("[ployd] drain: grace period over with " + last + " pending"); break; }
    const c = off ? null : await call("GET", %q);
    const n = c && typeof c.inflight === "number" ? c.inflight : 0;
    if (n !== last && n > 0) console.log("[ployd] drain: waiting for " + n + " pending (waitUntil " + c.waitUntil + ", requests " + c.requests + ")");
    last = n;
    if (n === 0 && Date.now() >= min) break;
    await sleep(1000);
  }
})().finally(() => process.exit(0));
`, DefaultInflightPort, minSeconds, maxSeconds, DrainPath, InflightPath)
}

// drainSeconds bounds the preStop wait for a grace period: everything but
// a small margin, never under MinDrainSeconds.
func drainSeconds(grace int64) (minS, maxS int64) {
	maxS = grace - drainMarginSeconds
	if maxS < MinDrainSeconds {
		maxS = MinDrainSeconds
	}
	return MinDrainSeconds, maxS
}

// preStopDrain is the app container's preStop hook for a grace period.
func preStopDrain(grace int64) *corev1.LifecycleHandler {
	minS, maxS := drainSeconds(grace)
	return &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"node", "-e", drainScript(minS, maxS)}}}
}

// Inflight is a pod's pending work as the preload reports it.
type Inflight struct {
	Inflight  int  `json:"inflight"`
	WaitUntil int  `json:"waitUntil"`
	Requests  int  `json:"requests"`
	Draining  bool `json:"draining"`
}

// InflightProbe reads the pending work of an environment's pods (the
// operator, from inside the cluster; team namespaces admit ployd-system).
type InflightProbe struct {
	// Port is the preload's listener (DefaultInflightPort).
	Port int
	// Client is the HTTP client (default: 2 s timeout).
	Client *http.Client
}

// Pending is the sum of the running pods' pending work. A pod that does
// not answer (no request served yet, no preload, gone) counts zero; a pod
// that answers with an error is an error, so a preview is never put to
// sleep on a guess.
func (p InflightProbe) Pending(ctx context.Context, pods []client.Object) (int, error) {
	hc := p.Client
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Second}
	}
	port := p.Port
	if port == 0 {
		port = DefaultInflightPort
	}
	total := 0
	for _, o := range pods {
		pod, ok := o.(*corev1.Pod)
		if !ok || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
			continue
		}
		u := "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(port)) + InflightPath
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, err
		}
		res, err := hc.Do(req)
		if err != nil {
			continue // not listening: nothing tracked there
		}
		var in Inflight
		err = json.NewDecoder(res.Body).Decode(&in)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK || err != nil {
			return 0, fmt.Errorf("pod %s: %s from %s", pod.Name, res.Status, InflightPath)
		}
		total += in.Inflight
	}
	return total, nil
}
