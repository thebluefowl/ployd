// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Helpers for the wave-4 suite: the chart installed with values-kind,
// port-forwards, the API and the fake GitHub's control endpoints, and
// diagnostics when a test fails.

var (
	installOnce sync.Once
	installErr  string
)

// installChart installs (or upgrades) the chart with values-kind.yaml once
// per run and waits for every Deployment in ployd-system.
func installChart(t *testing.T) {
	t.Helper()
	installOnce.Do(func() {
		root := repoRoot(t)
		chart := filepath.Join(root, "charts", "ployd")
		args := []string{"upgrade", "--install", release, chart,
			"--namespace", namespace, "--create-namespace",
			"-f", filepath.Join(chart, "values-kind.yaml"),
			"--set", "image.repository=" + env("PLOYD_IMAGE_REPO", "ployd.local"),
			"--set", "image.tag=" + env("PLOYD_IMAGE_TAG", "e2e"),
			"--set", "image.pullPolicy=Never",
			"--wait", "--timeout", "8m"}
		// The cluster came up with the bundled Prometheus and Loki
		// (PLOYD_OBSERVABILITY=lite make kind-up): alerts_test.go.
		if lvl := os.Getenv("PLOYD_E2E_OBSERVABILITY"); lvl != "" {
			args = append(args, "--set", "observability.level="+lvl)
		}
		out, err := runE(10*time.Minute, "helm", args...)
		if err != nil {
			installErr = fmt.Sprintf("helm install: %v\n%s", err, out)
			return
		}
		out, err = runE(6*time.Minute, "kubectl", "-n", namespace, "wait", "--for=condition=Available",
			"deployment", "--all", "--timeout=5m")
		if err != nil {
			installErr = fmt.Sprintf("deployments not available: %v\n%s", err, out)
		}
	})
	if installErr != "" {
		dumpDiagnostics(t, "install")
		t.Fatal(installErr)
	}
}

// runE is run without failing the test.
func runE(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// forward is a kubectl port-forward to a Service, restarted when it dies
// (it follows one pod, which a rollout or a crash replaces).
type forward struct {
	ns, target string
	port       int

	mu    sync.Mutex
	cmd   *exec.Cmd
	local string
	done  chan struct{}
}

var forwardRE = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+) ->`)

func portForward(t *testing.T, ns, target string, port int) *forward {
	t.Helper()
	f := &forward{ns: ns, target: target, port: port}
	if err := f.start(); err != nil {
		t.Fatalf("port-forward %s/%s: %v", ns, target, err)
	}
	t.Cleanup(f.stop)
	return f
}

func (f *forward) start() error {
	cmd := exec.Command("kubectl", "-n", f.ns, "port-forward", "--address", "127.0.0.1", f.target, fmt.Sprintf(":%d", f.port))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if m := forwardRE.FindStringSubmatch(sc.Text()); m != nil {
				select {
				case found <- "127.0.0.1:" + m[1]:
				default:
				}
			}
		}
	}()
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case local := <-found:
		f.cmd, f.local, f.done = cmd, local, done
		return nil
	case <-done:
		return fmt.Errorf("kubectl exited: %s", stderr.String())
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		return fmt.Errorf("no forwarding line after 30s: %s", stderr.String())
	}
}

// addr is the local address, restarting the forward if it exited.
func (f *forward) addr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.done:
		if err := f.start(); err != nil {
			return f.local // the caller's request fails and is retried
		}
	default:
	}
	return f.local
}

func (f *forward) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmd != nil && f.cmd.Process != nil {
		_ = f.cmd.Process.Kill()
	}
}

// apiClient calls ployd-api with the dev bootstrap token.
type apiClient struct {
	fw    *forward
	token string
	http  *http.Client
}

// do sends a JSON request; out (if non-nil) receives a 2xx JSON answer.
func (c *apiClient) do(method, path string, body, out any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://"+c.fw.addr()+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if out != nil && resp.StatusCode/100 == 2 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, b, fmt.Errorf("decoding %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, b, nil
}

// must is do, failing the test unless the answer is want.
func (c *apiClient) must(t *testing.T, want int, method, path string, body, out any) {
	t.Helper()
	code, b, err := c.do(method, path, body, out)
	if err != nil || code != want {
		t.Fatalf("%s %s: %d %v\n%s", method, path, code, err, b)
	}
}

// buildLog reads a build's log stream (SSE) for at most a few seconds.
func (c *apiClient) buildLog(id string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.fw.addr()+"/api/v1/builds/"+id+"/logs", nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "build log: " + err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return fmt.Sprintf("build log (%d):\n%s", resp.StatusCode, b)
}

// dumpDiagnostics logs the cluster's state for a failed test, and writes
// it to $PLOYD_E2E_ARTIFACTS/<name>.txt when that is set (CI uploads it).
func dumpDiagnostics(t *testing.T, name string, extra ...string) {
	t.Helper()
	var b strings.Builder
	for _, e := range extra {
		b.WriteString(e)
		b.WriteString("\n\n")
	}
	section := func(title string, args ...string) {
		out, err := runE(60*time.Second, "kubectl", args...)
		fmt.Fprintf(&b, "===== %s (kubectl %s)\n%s", title, strings.Join(args, " "), out)
		if err != nil {
			fmt.Fprintf(&b, "(error: %v)\n", err)
		}
		b.WriteString("\n")
	}
	section("pods", "get", "pods", "-A", "-o", "wide")
	deploys, _ := runE(30*time.Second, "kubectl", "-n", namespace, "get", "deployments", "-o", "name")
	for _, d := range strings.Fields(deploys) {
		section("logs "+d, "-n", namespace, "logs", d, "--all-containers", "--prefix", "--tail=400")
		section("previous logs "+d, "-n", namespace, "logs", d, "--all-containers", "--prefix", "--tail=100", "--previous")
	}
	pods, _ := runE(30*time.Second, "kubectl", "-n", "ployd-builds", "get", "pods", "-o", "name")
	for _, p := range strings.Fields(pods) {
		section("build pod "+p, "-n", "ployd-builds", "logs", p, "--all-containers", "--prefix", "--tail=400")
	}
	section("ployd resources", "get", "projects.ployd.dev,environments.ployd.dev,releases.ployd.dev,ploydconfigs.ployd.dev", "-A", "-o", "yaml")
	section("gateway resources", "get", "gateways,httproutes,referencegrants,certificates", "-A", "-o", "yaml")
	section("events", "get", "events", "-A", "--sort-by=.lastTimestamp")
	t.Log(b.String())
	if dir := os.Getenv("PLOYD_E2E_ARTIFACTS"); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, name+".txt"), []byte(b.String()), 0o644)
	}
}
