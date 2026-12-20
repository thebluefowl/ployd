// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// WP-20 part b acceptance: an error-rate rule fires within 6 minutes
// against a fixture that answers 500s. The cluster has the bundled
// Prometheus (PLOYD_OBSERVABILITY=lite make kind-up; the chart is installed
// with observability.level=lite, which this test sets).
//
// The vite-spa fixture gets a route whose destination the outbound guard
// refuses, so every request to /boom is a 502 from ployd-edge (counted in
// ployd_edge_environment_responses_total as 5xx). A webhook sink cannot
// receive from Ployd (the guard refuses cluster addresses), so the test
// reads the firing state of the rule and the alert.fired event from the API.
const viteToml = `# SPDX-License-Identifier: AGPL-3.0-only
# The e2e fixture states its framework and output directory, so the build
# does not depend on detection.
[build]
framework = "vite"
output = "dist"
`

const alertsToml = `[build]
framework = "vite"
output = "dist"

[[routes]]
source = "/boom"
destination = "http://169.254.169.254/latest/meta-data/"
`

func TestErrorRateAlertFires(t *testing.T) {
	if os.Getenv("PLOYD_E2E_ALERTS") == "" {
		t.Skip("PLOYD_E2E_ALERTS=1 runs it (CI job e2e-alerts): it needs the cluster made with PLOYD_OBSERVABILITY=lite make kind-up")
	}
	if os.Getenv("PLOYD_E2E_OBSERVABILITY") == "" {
		t.Setenv("PLOYD_E2E_OBSERVABILITY", "lite")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, fixtureRepo, projectSlug)
	host := projectSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	t.Cleanup(func() {
		if t.Failed() {
			prom, _ := runE(30*time.Second, "kubectl", "-n", "ployd-observability", "logs", "deploy/prometheus", "--tail=100")
			rules, _ := runE(30*time.Second, "kubectl", "-n", "ployd-observability", "get", "configmap", "ployd-alert-rules", "-o", "yaml")
			apiLogs, _ := runE(30*time.Second, "kubectl", "-n", namespace, "logs", "deploy/"+release+"-api", "--tail=200")
			opLogs, _ := runE(30*time.Second, "kubectl", "-n", namespace, "logs", "deploy/"+release+"-operator", "--tail=100")
			extra := []string{prom, rules, apiLogs, opLogs}
			for _, path := range []string{"/api/v1/rules", "/api/v1/alerts", "/api/v1/targets?state=active",
				"/api/v1/query?query=ployd_edge_environment_responses_total"} {
				out, err := runE(30*time.Second, "kubectl", "-n", "ployd-observability", "exec", "deploy/prometheus", "--",
					"wget", "-qO-", "http://localhost:9090"+path)
				extra = append(extra, fmt.Sprintf("prometheus %s: %v\n%s", path, err, out))
			}
			dumpDiagnostics(t, "alerts", extra...)
		}
		// Put the fixture back as committed (without a push).
		body, _ := json.Marshal(map[string]any{"repo": fixtureRepo, "branch": "main", "message": "Restore the fixture",
			"files": map[string]string{"ployd.toml": viteToml}})
		if resp, err := http.Post("http://"+gh.addr()+"/__fake/commit", "application/json", strings.NewReader(string(body))); err == nil {
			_ = resp.Body.Close()
		}
	})

	sha := fakePush(t, gh, map[string]any{"repo": fixtureRepo, "branch": "main", "message": "Answer 502 on /boom",
		"files": map[string]string{"ployd.toml": alertsToml}})
	waitForBuild(t, api, p.ID, sha)
	client := edgeClient(t)
	get := func(path string) (int, error) {
		resp, err := client.Get("https://" + host + path)
		if err != nil {
			return 0, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	waitFor(t, serveTimeout, "/boom to answer 502", func() error {
		if code, err := get("/boom"); err != nil || code != http.StatusBadGateway {
			return fmt.Errorf("%d %w", code, err)
		}
		return nil
	})
	envID := productionEnv(t, api, p.ID).ID

	var rule struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	started := time.Now()
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/environments/"+envID+"/alert-rules",
		map[string]any{"name": "5xx", "series": "error_rate", "threshold": 0.5, "forSeconds": 60, "severity": "critical"}, &rule)

	// Traffic: nothing but errors, one request a second.
	var stop atomic.Bool
	t.Cleanup(func() { stop.Store(true) })
	go func() {
		for !stop.Load() {
			_, _ = get("/boom")
			time.Sleep(time.Second)
		}
	}()

	waitFor(t, 6*time.Minute, "the rule to fire (alert.fired)", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/alert-rules/"+rule.ID, nil, &rule)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		if rule.State != "firing" {
			return fmt.Errorf("state %q", rule.State)
		}
		for _, ev := range listEvents(t, api, p.ID, "alert.fired") {
			if ev.Data["alertRuleId"] == rule.ID {
				return nil
			}
		}
		return fmt.Errorf("firing, but no alert.fired event yet")
	})
	t.Logf("fired %s after creation", time.Since(started).Round(time.Second))

	// The metrics endpoint answers with history from Prometheus.
	var m struct {
		Source string `json:"source"`
		Points []struct {
			Value float64 `json:"value"`
		} `json:"points"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/environments/"+envID+"/metrics?series=error_rate", nil, &m)
	if m.Source != "prometheus" || len(m.Points) == 0 {
		t.Fatalf("error_rate metrics: %+v", m)
	}
}
