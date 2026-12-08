// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

// Package e2e is the kind-based end-to-end suite. It expects the cluster
// from `make kind-up` and the images from `make kind-load`; run it with
// `make e2e`. Each wave's WP-IN package grows it.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	namespace = "ployd-system"
	release   = "ployd"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// run executes a command, failing the test with its output on error.
func run(t *testing.T, timeout time.Duration, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out.String())
	}
	return out.String()
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func TestMain(m *testing.M) {
	for _, tool := range []string{"kubectl", "helm"} {
		if _, err := exec.LookPath(tool); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: %s is not installed\n", tool)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

// The cluster dependencies from `make kind-up` are in place.
func TestClusterDependencies(t *testing.T) {
	run(t, 2*time.Minute, "kubectl", "wait", "--for=condition=Accepted", "gatewayclass/ployd", "--timeout=90s")
	run(t, 2*time.Minute, "kubectl", "wait", "--for=condition=Ready",
		"clusterissuer/ployd-selfsigned", "clusterissuer/ployd-dev-ca", "--timeout=90s")
	run(t, 2*time.Minute, "kubectl", "-n", "seaweedfs", "rollout", "status", "deploy/seaweedfs", "--timeout=90s")
}

// Acceptance (WP-00): `make e2e` installs the chart skeleton on kind.
func TestChartInstalls(t *testing.T) {
	chart := filepath.Join(repoRoot(t), "charts", "ployd")
	run(t, 4*time.Minute, "helm", "upgrade", "--install", release, chart,
		"--namespace", namespace, "--create-namespace",
		"--set", "image.repository="+env("PLOYD_IMAGE_REPO", "ployd.local"),
		"--set", "image.tag="+env("PLOYD_IMAGE_TAG", "e2e"),
		"--set", "image.pullPolicy=Never",
		"--wait", "--timeout", "3m")

	run(t, 2*time.Minute, "kubectl", "-n", namespace, "rollout", "status", "deploy/"+release+"-api", "--timeout=90s")

	// Reach the API through the Kubernetes API server's service proxy, so
	// the test needs no port-forward.
	for _, path := range []string{"healthz", "readyz"} {
		out := run(t, 30*time.Second, "kubectl", "get", "--raw",
			fmt.Sprintf("/api/v1/namespaces/%s/services/http:%s-api:http/proxy/%s", namespace, release, path))
		if strings.TrimSpace(out) != "ok" {
			t.Errorf("/%s answered %q", path, out)
		}
	}

	// The shared namespaces exist and carry Ployd's labels.
	out := run(t, 30*time.Second, "kubectl", "get", "namespace", "ployd-builds",
		"-o", "jsonpath={.metadata.labels.app\\.kubernetes\\.io/part-of}")
	if out != "ployd" {
		t.Errorf("ployd-builds part-of label = %q", out)
	}
}

// Acceptance (WP-01): the chart installs Ployd's six CRDs (charts/ployd/crds)
// and the API server accepts them. Runs after TestChartInstalls.
func TestCRDsEstablished(t *testing.T) {
	crds := []string{"projects", "environments", "releases", "domains", "jobs", "ploydconfigs"}
	args := []string{"wait", "--for=condition=Established", "--timeout=60s"}
	for _, c := range crds {
		args = append(args, "crd/"+c+".ployd.dev")
	}
	run(t, 90*time.Second, "kubectl", args...)
	// Each is served: listing it answers, even if empty.
	for _, c := range crds {
		run(t, 30*time.Second, "kubectl", "get", c+".ployd.dev", "-A")
	}
}
