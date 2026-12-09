// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-13 part b: server apps on kind.
//
//   - TestServerAppDeploysAndBrokenRolloutHalts: the Express fixture
//     (test/fixtures/express-app, WP-13 part a) deploys as a node-server
//     release and serves over HTTPS through the Gateway, straight to its
//     Service; a push whose server crashes at start builds fine, but its
//     rollout halts: the environment reports Failed, the old pods keep
//     serving the old response.
//   - TestAppNamespaceNetworkPolicy: a pod in a team namespace cannot reach
//     the Kubernetes API, Postgres, SeaweedFS, the registry or ployd-api,
//     while the same probe from a namespace without Ployd's policies can
//     (so the policy, not a missing service, is what blocks).

const (
	serverRepo   = "acme/express-app"
	serverSlug   = "express-app"
	failTimeout  = 6 * time.Minute
	probeTimeout = 3 * time.Minute
)

// e2eAPI is the API client with the bootstrap token, once the API is up.
func e2eAPI(t *testing.T) *apiClient {
	t.Helper()
	api := &apiClient{
		fw:    portForward(t, namespace, "svc/"+release+"-api", 80),
		token: env("PLOYD_E2E_BOOTSTRAP_TOKEN", "ployd-dev-bootstrap-token-e2e"),
		http:  &http.Client{Timeout: 30 * time.Second},
	}
	waitFor(t, 2*time.Minute, "the API to accept the bootstrap token", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})
	return api
}

// firstTeam is the bootstrap user's team.
func firstTeam(t *testing.T, api *apiClient) string {
	t.Helper()
	var teams struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/teams", nil, &teams)
	if len(teams.Items) == 0 {
		t.Fatal("the bootstrap user has no team")
	}
	return teams.Items[0].ID
}

// ensureProject creates (or finds) a project for repo.
func ensureProject(t *testing.T, api *apiClient, gh *forward, team, repo, slug string) project {
	t.Helper()
	owner, name, _ := strings.Cut(repo, "/")
	var p project
	code, body, err := api.do(http.MethodPost, "/api/v1/teams/"+team+"/projects", map[string]any{
		"name": slug, "slug": slug,
		"repo": map[string]any{"owner": owner, "name": name, "installationId": fakeInstallation(t, gh, repo)},
	}, &p)
	switch {
	case err == nil && code == http.StatusCreated:
	case err == nil && code == http.StatusConflict:
		p = findProject(t, api, team, slug)
	default:
		t.Fatalf("create project: %d %v\n%s", code, err, body)
	}
	return p
}

// teamNamespace is the namespace the operator made for a team.
func teamNamespace(t *testing.T, team string) string {
	t.Helper()
	var ns string
	waitFor(t, probeTimeout, "the team namespace", func() error {
		out, err := runE(30*time.Second, "kubectl", "get", "namespace", "-l", "ployd.dev/team="+team,
			"-o", "jsonpath={.items[0].metadata.name}")
		if err != nil || out == "" {
			return fmt.Errorf("%w %s", err, out)
		}
		ns = strings.TrimSpace(out)
		return nil
	})
	return ns
}

// serverEntry is the file the Express fixture's start script runs.
func serverEntry(t *testing.T, files fs.FS) string {
	t.Helper()
	b, err := fs.ReadFile(files, "package.json")
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Main    string            `json:"main"`
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		t.Fatal(err)
	}
	for _, f := range strings.Fields(pkg.Scripts["start"]) {
		if strings.HasSuffix(f, ".js") || strings.HasSuffix(f, ".mjs") || strings.HasSuffix(f, ".cjs") {
			return f
		}
	}
	if pkg.Main != "" {
		return pkg.Main
	}
	return "index.js"
}

func TestServerAppDeploysAndBrokenRolloutHalts(t *testing.T) {
	var files fs.FS
	for _, r := range fixtures.Repos() {
		if r.Owner+"/"+r.Name == serverRepo {
			files = r.Files
		}
	}
	if files == nil {
		t.Skip("the fake GitHub does not serve " + serverRepo + " (test/fixtures/express-app, WP-13 part a)")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, serverRepo, serverSlug)
	host := serverSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,svc,hpa,httproute,penv,prel", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "pods")
			dumpDiagnostics(t, "server-app", append(extra, out, desc)...)
		}
	})

	// First push: the fixture as committed deploys and serves through the
	// Gateway.
	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main"})
	lastBuild = waitForBuild(t, api, p.ID, sha)
	client := edgeClient(t)
	page := waitForPage(t, client, "https://"+host+"/", "")
	envSel := "ployd.dev/project=" + p.ID
	phase := func() string {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "environments.ployd.dev", "-l", envSel,
			"-o", `jsonpath={range .items[?(@.spec.kind=="production")]}{.status.phase}/{.status.currentRelease}{end}`)
		return strings.TrimSpace(out)
	}
	var good string
	waitFor(t, serveTimeout, "the environment to run the first release", func() error {
		ph, rel, _ := strings.Cut(phase(), "/")
		if ph != "Running" || rel == "" {
			return fmt.Errorf("phase %q release %q", ph, rel)
		}
		good = rel
		return nil
	})
	// The route goes straight to the app Service, not through ployd-edge.
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "httproute", "-l", envSel,
		"-o", "jsonpath={.items[*].spec.rules[0].backendRefs[0].name}")
	if err != nil || strings.Contains(out, "ployd-edge") || out == "" {
		t.Fatalf("route backends: %q %v", out, err)
	}

	// Second push: the server exits at start. The build succeeds; the
	// rollout does not.
	entry := serverEntry(t, files)
	sha2 := fakePush(t, gh, map[string]any{
		"repo": serverRepo, "branch": "main", "message": "Broken server",
		"files": map[string]string{entry: "console.error('e2e: this server crashes on purpose');\nprocess.exit(1);\n"},
	})
	lastBuild = waitForBuild(t, api, p.ID, sha2)
	waitFor(t, failTimeout, "the broken rollout to be marked failed", func() error {
		ph, rel, _ := strings.Cut(phase(), "/")
		if ph != "Failed" {
			return fmt.Errorf("phase %q", ph)
		}
		if rel != good {
			t.Fatalf("current release moved to %s although the rollout failed", rel)
		}
		return nil
	})
	// The old pods still serve the old answer.
	relID := strings.Replace(good, "-", "_", 1)
	out, err = runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/release="+relID,
		"-o", `jsonpath={range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}`)
	if err != nil || !strings.Contains(out, "True") {
		t.Fatalf("no ready pod of the old release %s: %q %v", relID, out, err)
	}
	resp, err := client.Get("https://" + host + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(b) != page {
		t.Fatalf("after the failed rollout: %d %.300s (want the first release's answer)", resp.StatusCode, b)
	}
}

// probeScript tries each host:port given as an argument and prints
// "PROBE host:port open|closed:<why>".
const probeScript = `const net = require("node:net");
const try1 = (hp) => new Promise((res) => {
  const i = hp.lastIndexOf(":"); const s = net.connect({host: hp.slice(0, i), port: +hp.slice(i + 1), timeout: 4000});
  s.on("connect", () => { s.destroy(); res("open"); });
  s.on("timeout", () => { s.destroy(); res("closed:timeout"); });
  s.on("error", (e) => res("closed:" + e.code));
});
(async () => { for (const hp of process.argv.slice(1)) console.log("PROBE " + hp + " " + await try1(hp)); })();`

// probe runs the probe in a pod in ns and returns host:port -> result.
func probe(t *testing.T, ns, name string, targets []string) map[string]string {
	t.Helper()
	image := env("PLOYD_IMAGE_REPO", "ployd.local") + "/ployd-builder:" + env("PLOYD_IMAGE_TAG", "e2e")
	// kindnet programs a new pod's policy from an informer a moment after
	// the pod starts (see TestBuildPodNetworkIsolation), so wait first.
	cmd := "sleep 10; node -e '" + strings.ReplaceAll(probeScript, "'", `'\''`) + "' " + strings.Join(targets, " ")
	pod := map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{"app": "ployd-e2e-probe"}},
		"spec": map[string]any{
			"restartPolicy":                "Never",
			"automountServiceAccountToken": false,
			"containers": []any{map[string]any{"name": "probe", "image": image, "imagePullPolicy": "IfNotPresent",
				"command": []any{"sh", "-c", cmd}}},
		},
	}
	b, _ := json.Marshal(pod)
	f := filepath.Join(t.TempDir(), name+".json")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = runE(60*time.Second, "kubectl", "-n", ns, "delete", "pod", name, "--ignore-not-found", "--wait=true")
	if out, err := runE(30*time.Second, "kubectl", "apply", "-f", f); err != nil {
		t.Fatalf("probe pod: %v %s", err, out)
	}
	t.Cleanup(func() { _, _ = runE(60*time.Second, "kubectl", "-n", ns, "delete", "pod", name, "--ignore-not-found") })
	waitFor(t, probeTimeout, "probe pod "+ns+"/"+name+" to finish", func() error {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "pod", name, "-o", "jsonpath={.status.phase}")
		switch out {
		case "Succeeded":
			return nil
		case "Failed":
			logs, _ := runE(30*time.Second, "kubectl", "-n", ns, "logs", name)
			t.Fatalf("probe pod failed:\n%s", logs)
		}
		return fmt.Errorf("phase %q", out)
	})
	logs, err := runE(30*time.Second, "kubectl", "-n", ns, "logs", name)
	if err != nil {
		t.Fatalf("probe logs: %v %s", err, logs)
	}
	res := map[string]string{}
	for _, line := range strings.Split(logs, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "PROBE" {
			res[f[1]] = f[2]
		}
	}
	return res
}

func TestAppNamespaceNetworkPolicy(t *testing.T) {
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	// Any project makes the team namespace and its policies.
	ensureProject(t, api, gh, team, fixtureRepo, projectSlug)
	ns := teamNamespace(t, team)
	waitFor(t, probeTimeout, "the team namespace's NetworkPolicies", func() error {
		out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "networkpolicy", "ployd-default-deny", "ployd-allow", "-o", "name")
		if err != nil {
			return fmt.Errorf("%w %s", err, out)
		}
		return nil
	})

	apiIP, _ := runE(30*time.Second, "kubectl", "-n", "default", "get", "endpointslices", "-l",
		"kubernetes.io/service-name=kubernetes", "-o", "jsonpath={.items[0].endpoints[0].addresses[0]}")
	apiPort, _ := runE(30*time.Second, "kubectl", "-n", "default", "get", "endpointslices", "-l",
		"kubernetes.io/service-name=kubernetes", "-o", "jsonpath={.items[0].ports[0].port}")
	// Shared services an app pod must never reach, when this install has
	// them (Loki, Prometheus and a BuildKit service are not part of the kind
	// setup yet; the policy blocks them by the same rule: every cluster
	// address is outside "internet").
	candidates := map[string]string{
		"kubernetes.default.svc.cluster.local:443":           "",
		"ployd-postgres.ployd-system.svc.cluster.local:5432": "ployd-system/ployd-postgres",
		"seaweedfs.seaweedfs.svc.cluster.local:8333":         "seaweedfs/seaweedfs",
		"ployd-registry.ployd-system.svc.cluster.local:5000": "ployd-system/ployd-registry",
		"ployd-api.ployd-system.svc.cluster.local:80":        "ployd-system/ployd-api",
		"loki.ployd-system.svc.cluster.local:3100":           "ployd-system/loki",
		"prometheus.ployd-system.svc.cluster.local:9090":     "ployd-system/prometheus",
	}
	var targets []string
	for hp, svc := range candidates {
		if svc != "" {
			svcNS, svcName, _ := strings.Cut(svc, "/")
			if _, err := runE(30*time.Second, "kubectl", "-n", svcNS, "get", "service", svcName); err != nil {
				t.Logf("skipping %s: no Service %s in this install", hp, svc)
				continue
			}
		}
		targets = append(targets, hp)
	}
	if apiIP != "" && apiPort != "" {
		targets = append(targets, strings.TrimSpace(apiIP)+":"+strings.TrimSpace(apiPort))
	}
	dns := "kube-dns.kube-system.svc.cluster.local:53"

	// Control: from a namespace without Ployd's policies every target is
	// reachable, so a "closed" below is the policy's doing.
	control := probe(t, "default", "ployd-e2e-netpol-control", targets)
	for _, hp := range targets {
		if control[hp] != "open" {
			t.Errorf("control probe cannot reach %s (%q): the target is not a valid check", hp, control[hp])
		}
	}
	got := probe(t, ns, "ployd-e2e-netpol", append([]string{dns}, targets...))
	t.Logf("from %s: %v", ns, got)
	if got[dns] != "open" {
		t.Errorf("app pods cannot reach DNS (%q): the policy blocks too much", got[dns])
	}
	for _, hp := range targets {
		if got[hp] == "open" || got[hp] == "" {
			t.Errorf("an app pod reached %s (%q)", hp, got[hp])
		}
	}
	if t.Failed() {
		pol, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "networkpolicy", "-o", "yaml")
		t.Logf("policies:\n%s", pol)
	}
}
