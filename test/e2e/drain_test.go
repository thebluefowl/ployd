// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// WP-16 on kind: a waitUntil task survives a deploy.
//
// The next-finmo-shape fixture's tl;dv webhook route answers at once and
// hands 50 s of work to waitUntil (imported from @vercel/functions, left
// unmodified: the preload ployd-build adds provides the request context
// that package reads). One second after the response a deploy starts (a
// rollback to the previous release: a rollout with no build in between, so
// the old pods are replaced within seconds, well inside the 50 s). The old
// pod must log that its work finished before it stops: its preStop hook
// waits on /__ployd/inflight, within the 90 s grace period Next.js apps get.

const (
	finmoRepo  = "acme/next-finmo-shape"
	finmoSlug  = "next-finmo-shape"
	drainWork  = 50 * time.Second
	drainGrace = 90 * time.Second
)

// drainLogs follows the logs of pods until they exit, collecting the lines.
type drainLogs struct {
	mu    sync.Mutex
	lines []string
	wg    sync.WaitGroup
}

func (l *drainLogs) follow(ctx context.Context, ns, pod string) error {
	cmd := exec.CommandContext(ctx, "kubectl", "-n", ns, "logs", "-f", "-c", "app", pod) //nolint:gosec // test
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			l.mu.Lock()
			l.lines = append(l.lines, pod+": "+sc.Text())
			l.mu.Unlock()
		}
		_ = cmd.Wait()
	}()
	return nil
}

func (l *drainLogs) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// setRuntimeEnv sets a production runtime env var, replacing its value
// when the project already has it (the Phase 1 gate uses the same project).
func setRuntimeEnv(t *testing.T, api *apiClient, projectID, key, value string) {
	t.Helper()
	code, b, err := api.do(http.MethodPost, "/api/v1/projects/"+projectID+"/env-vars",
		map[string]any{"key": key, "value": value, "kind": "runtime", "scope": "production"}, nil)
	if err == nil && code == http.StatusCreated {
		return
	}
	var list struct {
		Items []struct {
			ID    string `json:"id"`
			Key   string `json:"key"`
			Scope string `json:"scope"`
		} `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+projectID+"/env-vars", nil, &list)
	for _, v := range list.Items {
		if v.Key == key && v.Scope == "production" {
			api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/env-vars/"+v.ID, map[string]any{"value": value}, nil)
			return
		}
	}
	t.Fatalf("setting %s: %d %v %s", key, code, err, b)
}

// Run with PLOYD_E2E_DRAIN=1 (CI job e2e-drain-jobs): it builds the
// Next.js fixture twice and waits out a 50 s task, too long for the
// default e2e job. The Phase 1 gate checks the same on its own project.
func TestWaitUntilSurvivesADeploy(t *testing.T) {
	if env("PLOYD_E2E_DRAIN", "") != "1" {
		t.Skip("set PLOYD_E2E_DRAIN=1 to run (Next.js builds and a 50 s waitUntil task)")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, finmoRepo, finmoSlug)
	host := finmoSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	ns := teamNamespace(t, team)
	secret := "e2e-tldv-secret-" + fmt.Sprint(time.Now().UnixNano())
	setRuntimeEnv(t, api, p.ID, "TLDV_WEBHOOK_SECRET", secret)
	logs := &drainLogs{}
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,penv,prel", "-o", "wide")
			ev, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "events", "--sort-by=.lastTimestamp")
			dumpDiagnostics(t, "drain", out, ev, logs.text())
		}
	})

	envSel := "ployd.dev/project=" + p.ID
	current := func() (envID, rel string) {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "environments.ployd.dev", "-l", envSel,
			"-o", `jsonpath={range .items[?(@.spec.kind=="production")]}{.spec.id}/{.status.phase}/{.status.currentRelease}{end}`)
		parts := strings.SplitN(strings.TrimSpace(out), "/", 3)
		if len(parts) != 3 || parts[1] != "Running" {
			return "", ""
		}
		return parts[0], parts[2]
	}
	deployed := func(what string, not string) (string, string) {
		var envID, rel string
		waitFor(t, serveTimeout, what, func() error {
			envID, rel = current()
			if rel == "" || rel == not {
				return fmt.Errorf("environment %q release %q", envID, rel)
			}
			return nil
		})
		return envID, rel
	}

	// Two releases: the second serves, the first is what the deploy
	// rolls back to.
	sha := fakePush(t, gh, map[string]any{"repo": finmoRepo, "branch": "main"})
	waitForBuild(t, api, p.ID, sha)
	_, first := deployed("the first release to run", "")
	sha2 := fakePush(t, gh, map[string]any{"repo": finmoRepo, "branch": "main", "message": "Second release",
		"files": map[string]string{"lib/assets/e2e-drain.txt": "second release\n"}})
	waitForBuild(t, api, p.ID, sha2)
	envID, second := deployed("the second release to run", first)
	client := edgeClient(t)
	waitForPage(t, client, "https://"+host+"/api/health", "")

	// Follow the second release's pods before anything happens to them.
	secondID := strings.Replace(second, "-", "_", 1)
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/release="+secondID,
		"-o", `jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}`)
	pods := strings.Fields(out)
	if err != nil || len(pods) == 0 {
		t.Fatalf("pods of %s: %q %v", secondID, out, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), drainGrace+3*time.Minute)
	defer cancel()
	for _, pod := range pods {
		if err := logs.follow(ctx, ns, pod); err != nil {
			t.Fatal(err)
		}
	}

	// The request: 50 s of waitUntil work, answered at once.
	req, _ := http.NewRequest(http.MethodPost, "https://"+host+"/api/webhooks/meetings",
		strings.NewReader(fmt.Sprintf(`{"delayMs":%d}`, drainWork.Milliseconds())))
	req.Header.Set("x-webhook-secret", secret)
	req.Header.Set("content-type", "application/json")
	sent := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"queued":"meetings"`) {
		t.Fatalf("webhook: %d %s", resp.StatusCode, body)
	}
	if took := time.Since(sent); took > 10*time.Second {
		t.Fatalf("the route waited for its work (%s): waitUntil is not running it in the background", took)
	}

	// One second later, a deploy.
	time.Sleep(time.Second)
	deployAt := time.Now()
	firstID := strings.Replace(first, "-", "_", 1)
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/environments/"+envID+"/rollback",
		map[string]any{"releaseId": firstID}, nil)
	deployed("the rollback to run", second)

	// The old pods stop only after the work finished (logs -f ends when
	// they exit, at the latest at the grace period).
	done := make(chan struct{})
	go func() { logs.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("the old pods were still running %s after the deploy", time.Since(deployAt))
	}
	finished := "[background] meetings finished after 50000 ms"
	if !strings.Contains(logs.text(), finished) {
		t.Fatalf("the old pod stopped without finishing its waitUntil work (%s after the deploy); its log:\n%s",
			time.Since(deployAt).Round(time.Second), logs.text())
	}
	t.Logf("waitUntil work finished; old pods stopped %s after the deploy", time.Since(deployAt).Round(time.Second))
}
