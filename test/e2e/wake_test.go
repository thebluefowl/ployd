// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// WP-14: ployd-edge is the wake proxy of server-app previews.
//
// TestPreviewWakesOnFirstRequest deploys the Express fixture to
// production, opens a pull request through the fake GitHub so WP-12's
// preview flow builds and deploys its preview, lets the preview sleep
// after one idle minute (previewIdleMinutes 1, ployd-api's sweep) and
// checks that:
//   - the preview's HTTPRoute goes to ployd-edge, not to the app Service,
//     and it has no pods;
//   - 100 concurrent first requests are held by the edge, which sends
//     exactly ONE Wake (ployd_edge_wakes_total, and one preview.woken
//     event in ployd-api), and all of them get the app's answer;
//   - the first answer comes less than 5 s after the requests were sent.
func TestPreviewWakesOnFirstRequest(t *testing.T) {
	if os.Getenv("PLOYD_E2E_WAKE") == "" {
		t.Skip("PLOYD_E2E_WAKE=1 runs it (CI job e2e-wake): a server build would not fit the main e2e job")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, serverRepo, serverSlug)
	domain := env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	prodHost := serverSlug + "." + domain
	var prevHost string // the preview's, from the API once it exists
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,svc,httproute,penv,prel", "-o", "wide")
			routes, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "httproute", "-o", "yaml")
			edgeLogs, _ := runE(30*time.Second, "kubectl", "-n", namespace, "logs", "deploy/ployd-edge", "--tail=200")
			apiLogs, _ := runE(30*time.Second, "kubectl", "-n", namespace, "logs", "deploy/"+release+"-api", "--tail=200")
			dumpDiagnostics(t, "wake", append(extra, out, routes, edgeLogs, apiLogs)...)
		}
	})

	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main"})
	lastBuild = waitForBuild(t, api, p.ID, sha)
	warm := edgeClient(t)
	page := waitForPage(t, warm, "https://"+prodHost+"/", "")

	// Baseline: a request to the running production app.
	t0 := time.Now()
	if resp, err := warm.Get("https://" + prodHost + "/"); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	baseline := time.Since(t0)

	edgeMetrics := portForward(t, namespace, "deploy/ployd-edge", 9091)
	routesBefore := metric(t, edgeMetrics, "ployd_edge_routes")

	// The preview: pull request 1, public (protection is exercised by the
	// previews e2e), put to sleep by the idle sweep after one minute.
	setPreviewInstall(t, api, 10, "sleep_lru")
	api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/install", map[string]any{"previewIdleMinutes": 1}, nil)
	setProjectPreview(t, api, p.ID, false)
	const pr = 1
	branch := "pr-" + strconv.Itoa(pr)
	prSHA := fakePR(t, gh, map[string]any{"repo": serverRepo, "number": pr, "action": "opened", "headRef": branch})
	waitFor(t, buildTimeout, "PR "+branch+"'s build to succeed", func() error {
		for _, b := range prBuilds(t, api, p.ID, branch) {
			if b.CommitSHA != prSHA {
				continue
			}
			lastBuild = b.ID
			switch b.Status {
			case "succeeded", "skipped":
				return nil
			case "failed", "cancelled":
				t.Fatalf("PR build %s ended %s\n%s", b.ID, b.Status, api.buildLog(b.ID))
			}
		}
		return fmt.Errorf("not built yet")
	})
	var envID string
	waitFor(t, 2*serveTimeout, "the preview to be deployed and then put to sleep when idle", func() error {
		e, ok := previewOf(listEnvs(t, api, p.ID), pr)
		if !ok {
			return fmt.Errorf("PR %d has no preview environment yet", pr)
		}
		envID, prevHost = e.ID, e.Hostname
		if e.State != "sleeping" {
			return fmt.Errorf("preview %s is %q", e.ID, e.State)
		}
		return nil
	})
	t.Logf("preview %s (%s) of PR %d is asleep", envID, prevHost, pr)

	crName := strings.Replace(envID, "_", "-", 1)
	waitFor(t, serveTimeout, "the preview to be projected asleep", func() error {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "environments.ployd.dev", crName,
			"-o", "jsonpath={.status.phase}")
		if strings.TrimSpace(out) != "Sleeping" {
			return fmt.Errorf("phase %q", out)
		}
		return nil
	})
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "httproute", crName,
		"-o", "jsonpath={.spec.rules[*].backendRefs[*].name}")
	if err != nil || strings.TrimSpace(out) != "ployd-edge" {
		t.Fatalf("the preview's route goes to %q (%v), not ployd-edge only", out, err)
	}
	pods := func() string {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/environment="+envID,
			"--field-selector=status.phase!=Succeeded", "-o", "name")
		return strings.TrimSpace(out)
	}
	waitFor(t, probeTimeout, "the sleeping preview to have no pods", func() error {
		if p := pods(); p != "" {
			return fmt.Errorf("pods: %s", p)
		}
		return nil
	})
	// The edge has the preview's route (SLEEPING) and the Gateway sends
	// the hostname to the edge: /__ployd/* is the edge's own, so asking
	// for it reaches the edge without waking anything.
	waitFor(t, serveTimeout, "the edge to have the preview's route", func() error {
		if n := metric(t, edgeMetrics, "ployd_edge_routes"); n <= routesBefore {
			return fmt.Errorf("edge routes %v (before %v)", n, routesBefore)
		}
		return nil
	})
	waitFor(t, serveTimeout, "the Gateway to send the preview to the edge", func() error {
		resp, err := warm.Get("https://" + prevHost + "/__ployd/env.js")
		if err != nil {
			return err
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || string(b) != "Not found\n" {
			return fmt.Errorf("%d %q", resp.StatusCode, b)
		}
		return nil
	})
	if p := pods(); p != "" {
		t.Fatalf("checking the route woke the preview: %s", p)
	}
	wakesBefore := metric(t, edgeMetrics, "ployd_edge_wakes_total")
	wokenBefore := wokenEvents(t, envID)

	// 100 concurrent first requests.
	slow := *edgeClient(t)
	slow.Timeout = 45 * time.Second
	type answer struct {
		status int
		body   string
		took   time.Duration
		err    error
	}
	answers := make([]answer, 100)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range answers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := slow.Get("https://" + prevHost + "/")
			if err != nil {
				answers[i] = answer{err: err, took: time.Since(start)}
				return
			}
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			answers[i] = answer{status: resp.StatusCode, body: string(b), took: time.Since(start)}
		}(i)
	}
	wg.Wait()
	var took []time.Duration
	for i, a := range answers {
		if a.err != nil || a.status != http.StatusOK || a.body != page {
			t.Fatalf("request %d after %v: %d %v %.300s (want the app's page)", i, a.took, a.status, a.err, a.body)
		}
		took = append(took, a.took)
	}
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	summary(t, fmt.Sprintf("sleeping preview: 100 concurrent first requests answered 200 after %v (first) to %v (last); warm request %v",
		took[0].Round(time.Millisecond), took[len(took)-1].Round(time.Millisecond), baseline.Round(time.Millisecond)))
	if added := took[0] - baseline; added >= 5*time.Second {
		t.Fatalf("the first request took %v (%v over a warm request): want under 5 s added", took[0], added)
	}

	// Exactly one Wake: from the edge, and as seen by ployd-api.
	if n := metric(t, edgeMetrics, "ployd_edge_wakes_total") - wakesBefore; n != 1 {
		t.Fatalf("the edge sent %v Wakes for 100 concurrent first requests, want 1", n)
	}
	waitFor(t, probeTimeout, "one more preview.woken event", func() error {
		n := wokenEvents(t, envID)
		if n != wokenBefore+1 {
			return fmt.Errorf("%d preview.woken events, want %d", n, wokenBefore+1)
		}
		return nil
	})
	if p := pods(); strings.Count(p, "pod/") != 1 {
		t.Fatalf("awake preview pods: %q (want one)", p)
	}
}

// wokenEvents counts the preview.woken events of an environment.
func wokenEvents(t *testing.T, envID string) int {
	t.Helper()
	out := psql(t, fmt.Sprintf(`SELECT count(*) FROM events WHERE type = 'preview.woken' AND environment_id = '%s'`, envID))
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		t.Fatalf("preview.woken count %q: %v", out, err)
	}
	return n
}

// metric reads one unlabelled sample from ployd-edge's /metrics.
func metric(t *testing.T, fw *forward, name string) float64 {
	t.Helper()
	resp, err := http.Get("http://" + fw.addr() + "/metrics")
	if err != nil {
		t.Fatalf("edge metrics: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + ` (\S+)$`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("no %s in the edge's metrics", name)
	}
	v, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
