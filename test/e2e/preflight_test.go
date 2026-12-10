// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

// WP-31 installer preflight on real clusters.
//
// TestPreflightPassesOnReferenceKind runs in the main e2e job (kindnet, the
// reference kind setup from `make kind-up`): installChart runs the
// pre-install hook, and the test reads the report back from the ConfigMap
// and the Job's log.
//
// TestPreflightRefusesClusterWithoutNetworkPolicy runs only in the CI job
// e2e-preflight-flannel (PLOYD_E2E_CNI=flannel), on a kind cluster whose
// default CNI is replaced by flannel (hack/kind/flannel-up.sh). Flannel
// does not implement NetworkPolicy at all, so this proves, on a real CNI
// and not a simulation, that the probe pods' traffic is still delivered
// under a deny-all policy and that the hook then fails `helm install`.
// The Gateway API and object-store checks are skipped there (that cluster
// has neither), so the networkpolicy check is the only possible failure.
package e2e

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type preflightResult struct {
	Name, Title, Status, Message string
	Details                      []string
}

type preflightReport struct {
	Status  string
	Results []preflightResult
}

// preflightReportFrom reads the report the hook stored.
func preflightReportFrom(t *testing.T) (preflightReport, map[string]preflightResult) {
	t.Helper()
	raw := run(t, 30*time.Second, "kubectl", "-n", namespace, "get", "configmap", "ployd-preflight",
		"-o", `jsonpath={.data.report\.json}`)
	var rep preflightReport
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		t.Fatalf("report.json: %v\n%s", err, raw)
	}
	byName := map[string]preflightResult{}
	for _, r := range rep.Results {
		byName[r.Name] = r
	}
	return rep, byName
}

var preflightChecks = []string{"kubernetes-version", "networkpolicy", "storage-class", "builder-pool",
	"gateway-api", "dns01", "object-store", "postgres", "backup-plugin"}

func TestPreflightPassesOnReferenceKind(t *testing.T) {
	if env("PLOYD_E2E_CNI", "") == "flannel" {
		t.Skip("the flannel cluster is expected to fail the preflight")
	}
	installChart(t)

	rep, got := preflightReportFrom(t)
	if rep.Status == "fail" {
		t.Fatalf("preflight failed on the reference setup: %+v", rep.Results)
	}
	want := map[string][]string{
		"kubernetes-version": {"pass"},
		"networkpolicy":      {"pass"},
		"storage-class":      {"pass"},
		"builder-pool":       {"warn", "pass"}, // kind has no tainted builder nodes
		"gateway-api":        {"pass", "warn"},
		"dns01":              {"skip"}, // the dev CA, not ACME
		"object-store":       {"pass"},
		"postgres":           {"skip"}, // the dev database
		"backup-plugin":      {"skip"}, // values-kind.yaml: backups off (dev database)
	}
	for _, name := range preflightChecks {
		r, ok := got[name]
		if !ok {
			t.Errorf("check %s missing from the report", name)
			continue
		}
		if !slices.Contains(want[name], r.Status) {
			t.Errorf("check %s: %s %q %v, want one of %v", name, r.Status, r.Message, r.Details, want[name])
		}
	}

	// The hook's log prints every check (the Job is kept after a pass).
	logs := run(t, time.Minute, "kubectl", "-n", namespace, "logs", "job/"+release+"-preflight")
	t.Logf("preflight log:\n%s", logs)
	for _, r := range rep.Results {
		if !strings.Contains(logs, r.Title) {
			t.Errorf("log does not print %q", r.Title)
		}
	}
	if !strings.Contains(logs, "Result: PASSED") {
		t.Error("log has no verdict")
	}
	// The probe namespace is deleted.
	out := run(t, time.Minute, "kubectl", "get", "namespaces", "-l", "app.kubernetes.io/component=preflight",
		"-o", "jsonpath={range .items[*]}{.metadata.name}={.status.phase} {end}")
	for _, f := range strings.Fields(out) {
		if !strings.HasSuffix(f, "=Terminating") {
			t.Errorf("probe namespace left behind: %s", f)
		}
	}
}

func TestPreflightRefusesClusterWithoutNetworkPolicy(t *testing.T) {
	if env("PLOYD_E2E_CNI", "") != "flannel" {
		t.Skip("needs the flannel kind cluster (PLOYD_E2E_CNI=flannel, hack/kind/flannel-up.sh)")
	}
	// What this cluster is: flannel, which has no NetworkPolicy support.
	run(t, time.Minute, "kubectl", "-n", "kube-flannel", "rollout", "status", "daemonset/kube-flannel-ds", "--timeout=30s")

	chart := filepath.Join(repoRoot(t), "charts", "ployd")
	out, err := runE(10*time.Minute, "helm", "install", release, chart,
		"--namespace", namespace, "--create-namespace",
		"-f", filepath.Join(chart, "values-kind.yaml"),
		"--set", "image.repository="+env("PLOYD_IMAGE_REPO", "ployd.local"),
		"--set", "image.tag="+env("PLOYD_IMAGE_TAG", "e2e"),
		"--set", "image.pullPolicy=Never",
		"--set", "preflight.skip={gateway-api,object-store}",
		"--wait", "--timeout", "8m")
	t.Logf("helm install:\n%s", out)
	if err == nil {
		t.Fatal("helm install succeeded on a cluster whose CNI ignores NetworkPolicy")
	}
	if !strings.Contains(out, "pre-install") {
		t.Errorf("helm did not fail in the pre-install hook")
	}

	logs, _ := runE(time.Minute, "kubectl", "-n", namespace, "logs", "job/"+release+"-preflight")
	t.Logf("preflight log:\n%s", logs)
	rep, got := preflightReportFrom(t)
	if rep.Status != "fail" {
		t.Fatalf("report status %s", rep.Status)
	}
	np := got["networkpolicy"]
	if np.Status != "fail" || !strings.Contains(np.Message, "does not enforce NetworkPolicy") {
		t.Errorf("networkpolicy check: %s %q %v", np.Status, np.Message, np.Details)
	}
	for _, name := range preflightChecks {
		if r := got[name]; name != "networkpolicy" && r.Status == "fail" {
			t.Errorf("check %s also failed (%q): the failure is not down to NetworkPolicy alone", name, r.Message)
		}
	}
	if !strings.Contains(logs, "does not enforce NetworkPolicy") {
		t.Error("the hook's log does not say why")
	}
}
