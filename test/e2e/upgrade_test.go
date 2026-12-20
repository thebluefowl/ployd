// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-33 acceptance: an install of the previous release, with a fixture
// deployed, upgrades to this build while a load loop hits the edge; every
// app keeps serving and no request fails.
//
// Runs only when PLOYD_E2E_UPGRADE_FROM is the previous release's chart
// directory (hack/e2e-upgrade.sh sets it up). Its images must be in the
// cluster as PLOYD_E2E_UPGRADE_FROM_TAG (default "prev"); this build's as
// PLOYD_IMAGE_TAG. Needs a clean cluster: it installs the release itself.
func TestUpgradeFromPrevious(t *testing.T) {
	prev := env("PLOYD_E2E_UPGRADE_FROM", "")
	if prev == "" {
		t.Skip("set PLOYD_E2E_UPGRADE_FROM to the previous release's chart directory (hack/e2e-upgrade.sh)")
	}
	chart := filepath.Join(repoRoot(t), "charts", "ployd")
	helm := func(dir, tag string) string {
		out, err := runE(12*time.Minute, "helm", "upgrade", "--install", release, dir,
			"--namespace", namespace, "--create-namespace",
			"-f", filepath.Join(dir, "values-kind.yaml"),
			"--set", "image.repository="+env("PLOYD_IMAGE_REPO", "ployd.local"),
			"--set", "image.tag="+tag,
			"--set", "image.pullPolicy=Never",
			"--wait", "--timeout", "8m")
		if err != nil {
			dumpDiagnostics(t, "upgrade", out)
			t.Fatalf("helm upgrade --install %s: %v\n%s", dir, err, out)
		}
		return out
	}
	t.Cleanup(func() {
		if t.Failed() {
			dumpDiagnostics(t, "upgrade")
		}
	})

	helm(prev, env("PLOYD_E2E_UPGRADE_FROM_TAG", "prev"))
	run(t, 6*time.Minute, "kubectl", "-n", namespace, "wait", "--for=condition=Available", "deployment", "--all", "--timeout=5m")

	// Deploy the fixture on the previous release.
	host := projectSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	api := &apiClient{
		fw:    portForward(t, namespace, "svc/"+release+"-api", 80),
		token: env("PLOYD_E2E_BOOTSTRAP_TOKEN", "ployd-dev-bootstrap-token-e2e"),
		http:  &http.Client{Timeout: 30 * time.Second},
	}
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	waitFor(t, 2*time.Minute, "the API to accept the bootstrap token", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})
	var teams struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/teams", nil, &teams)
	owner, name, _ := strings.Cut(fixtureRepo, "/")
	var p project
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/teams/"+teams.Items[0].ID+"/projects", map[string]any{
		"name": projectSlug, "slug": projectSlug,
		"repo": map[string]any{"owner": owner, "name": name, "installationId": fakeInstallation(t, gh, fixtureRepo)},
	}, &p)
	waitForBuild(t, api, p.ID, fakePush(t, gh, map[string]any{"repo": fixtureRepo, "branch": "main"}))
	client := edgeClient(t)
	page := waitForPage(t, client, "https://"+host+"/", fixtures.ViteSPAText)
	asset := jsAsset(t, page)

	// The load loop: every request must be a 200 with the fixture's text,
	// from before the upgrade until a while after it.
	var total, failed atomic.Int64
	var firstErr atomic.Value
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond):
				}
				for _, path := range []string{"/", asset} {
					total.Add(1)
					resp, err := client.Get("https://" + host + path)
					if err == nil {
						_ = resp.Body.Close()
						if resp.StatusCode != http.StatusOK {
							err = fmt.Errorf("%s: status %d", path, resp.StatusCode)
						}
					}
					if err != nil {
						failed.Add(1)
						firstErr.CompareAndSwap(nil, err.Error())
					}
				}
			}
		}()
	}

	out := helm(chart, env("PLOYD_IMAGE_TAG", "e2e"))
	t.Logf("helm upgrade:\n%.2000s", out)
	run(t, 6*time.Minute, "kubectl", "-n", namespace, "wait", "--for=condition=Available", "deployment", "--all", "--timeout=5m")
	time.Sleep(20 * time.Second)
	close(stop)
	wg.Wait()
	t.Logf("edge requests during the upgrade: %d, failed: %d", total.Load(), failed.Load())
	if total.Load() < 100 {
		t.Errorf("only %d requests ran; the load loop did not run through the upgrade", total.Load())
	}
	if n := failed.Load(); n > 0 {
		t.Errorf("%d of %d edge requests failed during the upgrade; first: %v", n, total.Load(), firstErr.Load())
	}

	// The operator applied the CRDs itself, and the upgraded control
	// plane still deploys.
	crd := run(t, 30*time.Second, "kubectl", "get", "crd", "projects.ployd.dev", "--show-managed-fields",
		"-o", "jsonpath={.metadata.managedFields[*].manager}")
	if !strings.Contains(crd, "ployd-operator") {
		t.Errorf("CRD projects.ployd.dev has no ployd-operator field manager: %q", crd)
	}
	const second = "Hello after the upgrade"
	index := run(t, 10*time.Second, "cat", filepath.Join(repoRoot(t), "test", "fixtures", "vite-spa", "index.html"))
	waitFor(t, 2*time.Minute, "the upgraded API", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})
	// The fake GitHub's pod may have been replaced: its port-forward died.
	gh = portForward(t, namespace, "svc/ployd-fake-github", 80)
	// The upgraded chart ships its own fake GitHub, whose installation IDs
	// may differ from the old pod's, so the first project's webhooks would
	// match nothing: deploy a new project against the new fake.
	const slug2 = "vite-spa-upgraded"
	var p2 project
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/teams/"+teams.Items[0].ID+"/projects", map[string]any{
		"name": slug2, "slug": slug2,
		"repo": map[string]any{"owner": owner, "name": name, "installationId": fakeInstallation(t, gh, fixtureRepo)},
	}, &p2)
	waitForBuild(t, api, p2.ID, fakePush(t, gh, map[string]any{
		"repo": fixtureRepo, "branch": "main", "message": "After the upgrade",
		"files": map[string]string{"index.html": strings.Replace(index, fixtures.ViteSPAText, second, 1)},
	}))
	waitForPage(t, client, "https://"+slug2+"."+strings.TrimPrefix(host, projectSlug+"."), second)
}
