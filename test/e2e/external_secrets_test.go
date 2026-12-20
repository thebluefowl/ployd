// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// WP-28: an env var backed by an External Secrets Operator store reaches the
// pod, and rotating it restarts the pods. ESO runs with its "fake" provider
// (a ClusterSecretStore holding the values) in place of Vault; the path the
// operator and ESO take is the same. Needs ESO installed
// (hack/install-external-secrets.sh) and the fake GitHub, like the other
// server-app tests; CI job e2e-external-secrets.
func TestExternalSecretReachesPodAndRotationRestarts(t *testing.T) {
	if os.Getenv("PLOYD_E2E_ESO") == "" {
		t.Skip("PLOYD_E2E_ESO=1 runs it (CI job e2e-external-secrets): it needs External Secrets Operator in the cluster")
	}
	installChart(t)
	// The platform admin allows the store; the chart reaches the PloydConfig.
	chart := filepath.Join(repoRoot(t), "charts", "ployd")
	if out, err := runE(5*time.Minute, "helm", "upgrade", release, chart, "--namespace", namespace, "--reuse-values",
		"--set", "ployd.externalSecrets.allowedStores[0].name=fake", "--wait", "--timeout", "4m"); err != nil {
		t.Fatalf("helm upgrade: %v\n%s", err, out)
	}
	const remoteKey = "/secret/ployd/db"
	store := func(value string) {
		t.Helper()
		f := filepath.Join(t.TempDir(), "store.yaml")
		manifest := fmt.Sprintf(`apiVersion: external-secrets.io/v1
kind: ClusterSecretStore
metadata:
  name: fake
spec:
  provider:
    fake:
      data:
        - key: %s
          value: %q
`, remoteKey, value)
		if err := os.WriteFile(f, []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := runE(time.Minute, "kubectl", "apply", "-f", f); err != nil {
			t.Fatalf("kubectl apply the fake store: %v\n%s", err, out)
		}
	}
	store("hunter2-v1")

	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, serverRepo, serverSlug)
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,pods,externalsecrets,secrets", "-o", "wide")
			es, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "externalsecrets", "-o", "yaml")
			envs, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "environments.ployd.dev", "-o", "yaml")
			dumpDiagnostics(t, "external-secrets", append(extra, out, es, envs)...)
		}
	})

	// A store the admin did not allow is refused.
	api.must(t, http.StatusBadRequest, http.MethodPost, "/api/v1/projects/"+p.ID+"/env-vars", map[string]any{
		"key": "NOT_ALLOWED", "kind": "runtime", "scope": "production",
		"external": map[string]any{"store": "prod-vault", "key": remoteKey}}, nil)
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/projects/"+p.ID+"/env-vars", map[string]any{
		"key": "DB_PASSWORD", "kind": "runtime", "scope": "production",
		"external": map[string]any{"store": "fake", "key": remoteKey}}, nil)

	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main"})
	lastBuild = waitForBuild(t, api, p.ID, sha)

	pod := func() (name, value string) {
		out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/project="+p.ID+",ployd.dev/release",
			"--field-selector=status.phase=Running", "-o", "jsonpath={.items[0].metadata.name}")
		if err != nil || strings.TrimSpace(out) == "" {
			return "", ""
		}
		name = strings.TrimSpace(out)
		value, _ = runE(30*time.Second, "kubectl", "-n", ns, "exec", name, "--", "printenv", "DB_PASSWORD")
		return name, strings.TrimSpace(value)
	}
	var first string
	waitFor(t, serveTimeout, "the pod to read the Vault-backed value", func() error {
		n, v := pod()
		if v != "hunter2-v1" {
			return fmt.Errorf("pod %q has DB_PASSWORD %q", n, v)
		}
		first = n
		return nil
	})

	// Rotation: ESO refreshes the Secret (refreshInterval 1m), the operator
	// sees new data and rolls the pods.
	store("hunter2-v2")
	waitFor(t, 5*time.Minute, "the rotated value to reach a restarted pod", func() error {
		n, v := pod()
		if v != "hunter2-v2" || n == first {
			return fmt.Errorf("pod %q (was %q) has DB_PASSWORD %q", n, first, v)
		}
		return nil
	})
}
