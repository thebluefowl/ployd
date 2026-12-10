// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/thebluefowl/ployd/test/footprint"
)

// installDeadline is the WP-10 acceptance bound for `helm install` with
// the small profile to reach Ready.
const installDeadline = 5 * time.Minute

// Namespaces that are the cluster's own, not Ployd's: kind's control plane
// and storage provisioner. Build pods are not idle.
var notFootprint = map[string]bool{
	"kube-system":        true,
	"kube-public":        true,
	"kube-node-lease":    true,
	"local-path-storage": true,
	"ployd-builds":       true,
}

// Acceptance (WP-10): `helm install` with the small profile on a 3-node
// kind cluster (hack/kind/cluster-3node.yaml, prerequisites from
// hack/install-prereqs.sh --profile small) reaches Ready in under 5
// minutes, and the idle requests of every pod it and its prerequisites run
// stay within the documented floor and within the committed baseline's
// tolerance (charts/ployd/footprint/small.json).
//
// Runs only when PLOYD_E2E_PROFILE=small (CI job e2e-install-small): the
// default e2e job installs values-kind.yaml on one node instead.
func TestInstallSmallProfile(t *testing.T) {
	if os.Getenv("PLOYD_E2E_PROFILE") != "small" {
		t.Skip("set PLOYD_E2E_PROFILE=small on a cluster from hack/kind/cluster-3node.yaml + hack/install-prereqs.sh --profile small")
	}
	root := repoRoot(t)
	chart := filepath.Join(root, "charts", "ployd")
	args := []string{"--namespace", namespace,
		"-f", filepath.Join(chart, "values-small.yaml"),
		"-f", filepath.Join(root, "hack", "kind", "values-small-kind.yaml"),
		"--set", "image.repository=" + env("PLOYD_IMAGE_REPO", "ployd.local"),
		"--set", "image.tag=" + env("PLOYD_IMAGE_TAG", "e2e"),
		"--set", "image.pullPolicy=Never"}
	start := time.Now()
	out, err := runE(installDeadline+time.Minute, "helm", append([]string{"upgrade", "--install", release, chart,
		"--create-namespace", "--wait", "--timeout", installDeadline.String()}, args...)...)
	if err != nil {
		dumpDiagnostics(t, "install-small", out)
		t.Fatalf("helm install with the small profile: %v\n%s", err, out)
	}
	remaining := max(installDeadline-time.Since(start), 5*time.Second)
	if out, err := runE(remaining+30*time.Second, "kubectl", "-n", namespace, "wait", "pods", "--all",
		"--for=condition=Ready", "--field-selector=status.phase!=Succeeded",
		fmt.Sprintf("--timeout=%ds", int(remaining.Seconds()))); err != nil {
		dumpDiagnostics(t, "install-small", out)
		t.Fatalf("pods in %s not Ready: %v\n%s", namespace, err, out)
	}
	elapsed := time.Since(start)
	summary(t, fmt.Sprintf("helm install (small profile) reached Ready in %s (limit %s)", elapsed.Round(time.Second), installDeadline))
	if elapsed > installDeadline {
		dumpDiagnostics(t, "install-small")
		t.Errorf("the small profile took %s to reach Ready, over %s", elapsed.Round(time.Second), installDeadline)
	}

	// The API answers through the API server's service proxy.
	for _, path := range []string{"healthz", "readyz"} {
		got := run(t, 30*time.Second, "kubectl", "get", "--raw",
			fmt.Sprintf("/api/v1/namespaces/%s/services/http:%s-api:http/proxy/%s", namespace, release, path))
		if strings.TrimSpace(got) != "ok" {
			t.Errorf("/%s answered %q", path, got)
		}
	}

	// Backups are on in the profile (w6bak).
	checkBackupsOn(t)

	// Idle footprint of the live pods.
	pods := run(t, time.Minute, "kubectl", "get", "pods", "-A", "-o", "json")
	live, err := footprint.Live([]byte(pods), func(p corev1.Pod) bool {
		return notFootprint[p.Namespace] || p.Labels["app.kubernetes.io/component"] == "fake-github"
	})
	if err != nil {
		t.Fatal(err)
	}
	table := footprint.Table(live)
	t.Logf("idle requests by namespace:\n%s", table)
	summary(t, "Idle requests by namespace (small profile):\n\n```\n"+table+"```")
	if dir := os.Getenv("PLOYD_E2E_ARTIFACTS"); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
		b, _ := json.MarshalIndent(live, "", "  ")
		_ = os.WriteFile(filepath.Join(dir, "footprint-small.json"), b, 0o644)
	}
	base, err := footprint.ReadBaseline(filepath.Join(chart, "footprint", "small.json"))
	if err != nil {
		t.Fatal(err)
	}
	if over := live.Total.Within(base.Floor, 0); len(over) > 0 {
		t.Errorf("the live small install requests more than the documented floor (%v): %s", base.Floor, strings.Join(over, ", "))
	}
	if over := live.Total.Within(base.Total, base.Tolerance); len(over) > 0 {
		t.Errorf("the live small install requests more than %.0f%% over the baseline (%v): %s\n"+
			"Something runs that the profile does not declare (hack/prereqs/small.env, values-small.yaml).",
			base.Tolerance*100, base.Total, strings.Join(over, ", "))
	}
}

// summary appends a line to the GitHub Actions job summary when there is one.
func summary(t *testing.T, line string) {
	t.Helper()
	t.Log(line)
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, line)
}

// walSegmentDir is a folder of barman-cloud's WAL archive: the first 16
// hex digits of a segment name (timeline and log).
var walSegmentDir = regexp.MustCompile(`\b[0-9A-F]{16}\b`)

// checkBackupsOn (w6bak): the small profile installs with backups on: the
// ScheduledBackup exists, CloudNativePG reports continuous archiving, and
// the first WAL segment is in the bundled object store under
// backups/postgres/ployd-pg/wals/ (seen through SeaweedFS's filer, where
// the bucket is /buckets/<bucket>).
func checkBackupsOn(t *testing.T) {
	t.Helper()
	start := time.Now()
	got := run(t, 30*time.Second, "kubectl", "-n", namespace, "get", "scheduledbackups.postgresql.cnpg.io", "ployd-pg-scheduled",
		"-o", "jsonpath={.spec.schedule} {.spec.method} {.spec.cluster.name}")
	if got != "0 0 3 * * * plugin ployd-pg" {
		t.Errorf("ScheduledBackup ployd-pg-scheduled: %q", got)
	}
	waitFor(t, 5*time.Minute, "CloudNativePG to report ContinuousArchiving", func() error {
		out, err := runE(30*time.Second, "kubectl", "-n", namespace, "get", "clusters.postgresql.cnpg.io", "ployd-pg",
			"-o", `jsonpath={.status.conditions[?(@.type=="ContinuousArchiving")].status} {.status.conditions[?(@.type=="ContinuousArchiving")].message}`)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if !strings.HasPrefix(out, "True") {
			return fmt.Errorf("ContinuousArchiving %q", out)
		}
		return nil
	})
	dir := "/buckets/ployd/backups/postgres/ployd-pg/wals/"
	waitFor(t, 3*time.Minute, "the first WAL archive in object storage", func() error {
		out, err := runE(time.Minute, "kubectl", "-n", "seaweedfs", "exec", "deploy/seaweedfs", "--",
			"sh", "-c", "echo 'fs.ls "+dir+"' | weed shell")
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if !walSegmentDir.MatchString(out) {
			return errors.New("no WAL folder under " + dir + " yet: " + strings.TrimSpace(out))
		}
		return nil
	})
	summary(t, fmt.Sprintf("backups on: ScheduledBackup present, WAL archiving to s3://ployd/backups/postgres/ployd-pg (first segment seen %s after Ready)",
		time.Since(start).Round(time.Second)))
}
