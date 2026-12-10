// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"crypto/rand"
	"fmt"
	"io"
	"math/big"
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
// production, then adds a SLEEPING preview environment running the same
// image straight in Postgres (preview creation from pull requests is
// WP-12's; the wave-7 integration rewires this to it) and checks that:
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
	prevHost := serverSlug + "-pr-1." + domain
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

	var prodEnv, prodRel string
	waitFor(t, serveTimeout, "the production release in Postgres", func() error {
		row := psql(t, fmt.Sprintf(`SELECT id || '|' || coalesce(current_release_id, '') FROM environments
			WHERE project_id = '%s' AND kind = 'production'`, p.ID))
		prodEnv, prodRel, _ = strings.Cut(row, "|")
		if prodRel == "" {
			return fmt.Errorf("no current release yet (%q)", row)
		}
		return nil
	})

	edgeMetrics := portForward(t, namespace, "deploy/ployd-edge", 9091)
	routesBefore := metric(t, edgeMetrics, "ployd_edge_routes")

	// The preview: a sleeping environment running the production image,
	// public (protection is WP-12's to exercise). One transaction, with
	// outbox rows so the operator projects it.
	envID, relID := newID("env"), newID("rel")
	psql(t, fmt.Sprintf(`BEGIN;
UPDATE projects SET protect_previews = false WHERE id = '%[1]s';
INSERT INTO environments (id, project_id, kind, ref_pr, hostname, state, asleep)
  VALUES ('%[2]s', '%[1]s', 'preview', 1, '%[3]s', 'sleeping', true);
CREATE TEMP TABLE wake_rel AS SELECT * FROM releases WHERE id = '%[4]s';
UPDATE wake_rel SET id = '%[5]s', environment_id = '%[2]s';
INSERT INTO releases SELECT * FROM wake_rel;
UPDATE environments SET current_release_id = '%[5]s' WHERE id = '%[2]s';
INSERT INTO outbox (kind, object_id) VALUES ('release', '%[5]s'), ('environment', '%[2]s');
COMMIT;`, p.ID, envID, prevHost, prodRel, relID))
	t.Logf("preview %s (%s) from production %s release %s", envID, prevHost, prodEnv, prodRel)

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
	waitFor(t, probeTimeout, "one preview.woken event", func() error {
		n := psql(t, fmt.Sprintf(`SELECT count(*) FROM events WHERE type = 'preview.woken' AND environment_id = '%s'`, envID))
		if n != "1" {
			return fmt.Errorf("%s preview.woken events", n)
		}
		return nil
	})
	if p := pods(); strings.Count(p, "pod/") != 1 {
		t.Fatalf("awake preview pods: %q (want one)", p)
	}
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

// newID is a Ployd id with prefix: 26 lowercase base-36 characters.
func newID(prefix string) string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	var b strings.Builder
	for range 26 {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			panic(err)
		}
		b.WriteByte(alphabet[n.Int64()])
	}
	return prefix + "_" + b.String()
}
