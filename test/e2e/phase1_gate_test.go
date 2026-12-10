// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
	"github.com/thebluefowl/ployd/test/fixtures/gen"
)

// The Phase 1 gate (docs/PHASE1.md): a synthetic fixture with the shape of
// a typical internal dashboard (test/fixtures/next-app-shape) is pushed to
// Ployd on kind and
//
//   - builds as a Next.js standalone node-server release, whose
//     /_next/static and public/ files ployd-edge serves (WP-15);
//   - every one of its 170 route handlers answers: health 200, the routes
//     behind the middleware 401 without the session cookie and 200 with
//     it, routes that check for themselves likewise, crons only with
//     Bearer CRON_SECRET, the signed webhooks only when signed, and the
//     .pptx route returns the bundled file;
//   - env vars set through the API reach the app (all 37 names);
//   - ployd.toml's [deploy] pre runs on the new release before traffic
//     moves: it writes a fresh marker to a sink, and the release's first
//     request (its readiness check) reads that marker (WP-30);
//   - its 10 ployd.toml jobs become HTTP jobs, a job runs on demand and on
//     a one-minute schedule with Bearer CRON_SECRET, a run is skipped
//     rather than overlap one in progress, and the two five-minute jobs run
//     on their own schedule (WP-19a);
//   - a 50 s waitUntil task, on the @ployd/functions route and on an
//     unmodified @vercel/functions route, finishes on the old pod across a
//     redeploy started 1 s after the response (WP-16).
//
// It needs the whole wave-6 system and takes about 30 minutes, so it runs
// only with PLOYD_E2E_PHASE1=1 (`make e2e-phase1`, CI job e2e-phase1).

const (
	gateRepo = "acme/next-app-shape"
	gateSlug = "app-gate"
	// A cold Next.js build of 170 routes in the build pod: npm ci, next
	// build, the image, the static upload.
	gateBuildTimeout = 25 * time.Minute
	// The cookie lib/session.ts accepts.
	gateCookie = "app_session=gate@example.com"
	// The waitUntil task's length: 50 s, as WP-16's acceptance says.
	gateBackgroundMs = 50_000
	// The sink the fixture's pre-deploy script writes to
	// (gen.PreDeploySink), a Service in the team namespace.
	sinkName = "ployd-e2e-sink"
)

// The four secrets the fixture checks, set through the API.
type gateSecrets struct {
	cron, signing, webhook, token string
}

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestPhase1Gate(t *testing.T) {
	if os.Getenv("PLOYD_E2E_PHASE1") != "1" {
		t.Skip("PLOYD_E2E_PHASE1=1 runs the Phase 1 gate (about 30 minutes)")
	}
	files := fixtures.Bench("next-app-shape")
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, gateRepo, gateSlug)
	host := gateSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	base := "https://" + host
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "deploy,rs,pods,jobs,svc,httproute,penv,prel,pjob", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "pods")
			routes, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "httproute", "-o", "yaml")
			dumpDiagnostics(t, "phase1-gate", append(extra, out, desc, routes)...)
		}
	})

	// Creating the project builds and deploys the fixture as committed (the
	// release the redeploy below rolls back to); let that finish first, so
	// its pre command cannot write to the sink after this deploy's.
	client := edgeClient(t)
	settleFirstDeploy(t, api, client, p.ID, base)

	// The pre-deploy sink, holding a stale value until the deploy's pre
	// command replaces it.
	sink := startSink(t, ns)
	stale := "stale-" + randHex(t, 4)
	sink.put(t, stale)

	// Env vars through the API: every name .env.example lists, with fresh
	// secrets for the four the fixture checks.
	sec := gateSecrets{cron: randHex(t, 16), signing: randHex(t, 16), webhook: randHex(t, 16), token: randHex(t, 20)}
	names := importGateEnv(t, api, p.ID, files, sec)

	// The push this gate deploys: the fixture with its marker changed.
	marker := "next-app-shape marker gate-" + randHex(t, 4)
	pushedAt := time.Now()
	sha := fakePush(t, gh, map[string]any{
		"repo": gateRepo, "branch": "main", "message": "Phase 1 gate",
		"files": map[string]string{"lib/marker.ts": "// SPDX-License-Identifier: AGPL-3.0-only\nexport const marker = " + strconv.Quote(marker) + ";\n"},
	})
	lastBuild = waitForBuildWithin(t, api, p.ID, sha, gateBuildTimeout)
	var health gateHealth
	waitFor(t, serveTimeout, "the gate release to serve /api/health", func() error {
		h, err := getHealth(client, base)
		if err != nil {
			return err
		}
		if h.Marker != marker {
			return fmt.Errorf("marker %q", h.Marker)
		}
		health = h
		return nil
	})
	prod := productionEnv(t, api, p.ID)
	current := prod.CurrentReleaseID
	t.Logf("release %s serves %s", current, marker)

	t.Run("NextStandaloneWithStaticOnEdge", func(t *testing.T) {
		var rel struct {
			Workload string `json:"workload"`
		}
		api.must(t, http.StatusOK, http.MethodGet, "/api/v1/releases/"+current, nil, &rel)
		if rel.Workload != "node-server" {
			t.Errorf("release workload %q, want node-server", rel.Workload)
		}
		checkStaticSplit(t, ns, p.ID, client, base)
	})

	t.Run("EveryRouteAnswers", func(t *testing.T) {
		checkEveryRoute(t, client, base, files, sec, marker)
	})

	t.Run("EnvVarsReachTheApp", func(t *testing.T) {
		if health.EnvConfigured != len(names) {
			t.Errorf("the app sees %d configured env vars, want %d", health.EnvConfigured, len(names))
		}
		var list struct {
			Items []struct {
				Key string `json:"key"`
			} `json:"items"`
			Missing []string `json:"missing"`
		}
		api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+p.ID+"/env-vars?scope=production", nil, &list)
		have := map[string]bool{}
		for _, v := range list.Items {
			have[v.Key] = true
		}
		for _, n := range names {
			if !have[n] {
				t.Errorf("env var %s is not listed", n)
			}
		}
		if len(list.Missing) != 0 {
			t.Errorf("missing %v although every .env.example name is set", list.Missing)
		}
	})

	t.Run("PreDeployRunsBeforeTraffic", func(t *testing.T) {
		val, at := sink.get(t)
		if val == stale || !strings.HasPrefix(val, "pre-") {
			t.Fatalf("the sink holds %q: the pre-deploy command did not run on this deploy", val)
		}
		if health.PreDeploy != val {
			t.Errorf("the release's first request read %q from the sink, want %q (the pre command ran after it)", health.PreDeploy, val)
		}
		first := firstPodCreated(t, ns, current)
		if !first.IsZero() && at.Truncate(time.Second).After(first) {
			t.Errorf("the pre command wrote at %s, after the release's first pod was created at %s", at, first)
		}
		waitFor(t, time.Minute, "a deploy.pre.finished event", func() error {
			evs := listEvents(t, api, p.ID, "deploy.pre.finished")
			for _, e := range evs {
				if e.OccurredAt.After(pushedAt) {
					if s, ok := e.Data["status"].(string); ok && s != "succeeded" {
						return fmt.Errorf("deploy.pre.finished with status %q: %v", s, e.Data)
					}
					return nil
				}
			}
			return fmt.Errorf("%d deploy.pre.finished events, none since the push", len(evs))
		})
	})

	var jobsSeen time.Time
	t.Run("HTTPJobs", func(t *testing.T) {
		jobsSeen = checkJobs(t, api, p.ID)
	})

	t.Run("WaitUntilAcrossRedeploy", func(t *testing.T) {
		checkWaitUntilAcrossRedeploy(t, api, gh, client, base, ns, p.ID, prod.ID, current, sec)
	})

	t.Run("FiveMinuteJobsRunOnSchedule", func(t *testing.T) {
		if jobsSeen.IsZero() {
			t.Skip("the jobs were not created")
		}
		jobs := listGateJobs(t, api, p.ID)
		for _, c := range gen.NextAppCrons {
			if !strings.HasPrefix(c.Schedule, "*/5 ") {
				continue
			}
			j, ok := jobs[c.Name]
			if !ok {
				t.Errorf("no job %s", c.Name)
				continue
			}
			// Within two periods of the jobs appearing.
			wait := time.Until(jobsSeen.Add(11 * time.Minute))
			if wait < time.Minute {
				wait = time.Minute
			}
			waitFor(t, wait, c.Name+" to run on its schedule", func() error {
				for _, r := range jobRuns(t, api, j.ID) {
					if r.Trigger == "schedule" && r.Status == "succeeded" && r.HTTPStatus == http.StatusOK {
						return nil
					}
				}
				return fmt.Errorf("no succeeded scheduled run yet")
			})
		}
	})
}

// --------------------------------------------------------------- setup

// importGateEnv sets every name in .env.example as a production runtime
// var through the API and returns the names.
func importGateEnv(t *testing.T, api *apiClient, projectID string, files fs.FS, sec gateSecrets) []string {
	t.Helper()
	ex, err := fs.ReadFile(files, ".env.example")
	if err != nil {
		t.Fatal(err)
	}
	fixed := map[string]string{
		"CRON_SECRET": sec.cron, "CHAT_SIGNING_SECRET": sec.signing,
		"WEBHOOK_SECRET": sec.webhook, "INTEGRATION_API_TOKEN": sec.token,
	}
	var names []string
	var dotenv strings.Builder
	for _, line := range strings.Split(string(ex), "\n") {
		name, _, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		v, ok := fixed[name]
		if !ok {
			v = "gate-" + strings.ToLower(name)
		}
		names = append(names, name)
		fmt.Fprintf(&dotenv, "%s=%s\n", name, v)
	}
	var res struct {
		Created []string `json:"created"`
		Updated []string `json:"updated"`
		Skipped []string `json:"skipped"`
	}
	api.must(t, http.StatusOK, http.MethodPost, "/api/v1/projects/"+projectID+"/env-vars/import", map[string]any{
		"dotenv": dotenv.String(), "scope": "production", "kind": "runtime", "overwrite": true,
	}, &res)
	if len(res.Created)+len(res.Updated) != len(names) {
		t.Fatalf("env import: created %d, updated %d, skipped %v; want all %d", len(res.Created), len(res.Updated), res.Skipped, len(names))
	}
	return names
}

func waitForBuildWithin(t *testing.T, api *apiClient, projectID, sha string, timeout time.Duration) string {
	t.Helper()
	var id string
	waitFor(t, timeout, "the build of "+sha[:12], func() error {
		var list struct {
			Items []build `json:"items"`
		}
		code, b, err := api.do(http.MethodGet, "/api/v1/projects/"+projectID+"/builds?branch=main&limit=50", nil, &list)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("list builds: %d %w %s", code, err, b)
		}
		for _, bl := range list.Items {
			if bl.CommitSHA != sha {
				continue
			}
			id = bl.ID
			switch bl.Status {
			case "succeeded":
				return nil
			case "failed", "cancelled":
				t.Fatalf("build %s %s: %s\n%s", bl.ID, bl.Status, bl.FailureReason, api.buildLog(bl.ID))
			}
			return fmt.Errorf("build %s is %s", bl.ID, bl.Status)
		}
		return fmt.Errorf("no build of %s yet", sha[:12])
	})
	return id
}

// settleFirstDeploy waits until no build of the project is queued or
// running and, when one succeeded, until the app answers.
func settleFirstDeploy(t *testing.T, api *apiClient, client *http.Client, projectID, base string) {
	t.Helper()
	succeeded := false
	start := time.Now()
	waitFor(t, gateBuildTimeout, "the project's first builds to finish", func() error {
		var list struct {
			Items []build `json:"items"`
		}
		code, b, err := api.do(http.MethodGet, "/api/v1/projects/"+projectID+"/builds?limit=50", nil, &list)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("list builds: %d %w %s", code, err, b)
		}
		if len(list.Items) == 0 && time.Since(start) < 30*time.Second {
			return fmt.Errorf("no build yet")
		}
		for _, bl := range list.Items {
			switch bl.Status {
			case "queued", "running":
				return fmt.Errorf("build %s is %s", bl.ID, bl.Status)
			case "succeeded":
				succeeded = true
			}
		}
		return nil
	})
	if succeeded {
		waitFor(t, serveTimeout, "the first release to serve", func() error {
			_, err := getHealth(client, base)
			return err
		})
	}
}

type gateHealth struct {
	OK            bool   `json:"ok"`
	Marker        string `json:"marker"`
	EnvConfigured int    `json:"envConfigured"`
	PreDeploy     string `json:"preDeploy"`
	Background    struct {
		Pending, Completed int
	} `json:"background"`
}

func getHealth(c *http.Client, base string) (gateHealth, error) {
	var h gateHealth
	resp, err := c.Get(base + "/api/health")
	if err != nil {
		return h, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return h, fmt.Errorf("%d %.300s", resp.StatusCode, b)
	}
	if err := json.Unmarshal(b, &h); err != nil {
		return h, fmt.Errorf("%w: %.300s", err, b)
	}
	return h, nil
}

type apiEnvironment struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	CurrentReleaseID string `json:"currentReleaseId"`
}

func productionEnv(t *testing.T, api *apiClient, projectID string) apiEnvironment {
	t.Helper()
	var list struct {
		Items []apiEnvironment `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+projectID+"/environments?kind=production", nil, &list)
	for _, e := range list.Items {
		if e.Kind == "production" {
			return e
		}
	}
	t.Fatalf("no production environment: %+v", list.Items)
	return apiEnvironment{}
}

type apiEvent struct {
	Type       string         `json:"type"`
	OccurredAt time.Time      `json:"occurredAt"`
	Data       map[string]any `json:"data"`
}

func listEvents(t *testing.T, api *apiClient, projectID, typ string) []apiEvent {
	t.Helper()
	var list struct {
		Items []apiEvent `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/events?project="+projectID+"&type="+typ+"&limit=100", nil, &list)
	return list.Items
}

// --------------------------------------------------------------- sink

// sinkServer keeps the last value PUT to it and answers GET with
// {"value", "at"} (ms since the epoch); it runs on node in the builder
// image, like the network probe.
const sinkServer = `const http = require("node:http");
let value = "", at = 0;
http.createServer((req, res) => {
  if (req.method === "PUT") {
    let b = "";
    req.on("data", (c) => (b += c));
    req.on("end", () => { value = b; at = Date.now(); console.log("PUT " + value); res.end("ok"); });
    return;
  }
  res.setHeader("content-type", "application/json");
  res.end(JSON.stringify({ value, at }));
}).listen(8080, () => console.log("sink on 8080"));`

type sink struct{ ns string }

// startSink runs the sink and its Service in the team namespace, where
// the app's pods and the pre-deploy Job may reach it (ployd-allow lets a
// team's pods talk to each other).
func startSink(t *testing.T, ns string) *sink {
	t.Helper()
	image := env("PLOYD_IMAGE_REPO", "ployd.local") + "/ployd-builder:" + env("PLOYD_IMAGE_TAG", "e2e")
	objs := []map[string]any{
		{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": sinkName, "namespace": ns, "labels": map[string]any{"app": sinkName}},
			"spec": map[string]any{
				"automountServiceAccountToken": false,
				"containers": []any{map[string]any{
					"name": "sink", "image": image, "imagePullPolicy": "IfNotPresent",
					"command":        []any{"node", "-e", sinkServer},
					"ports":          []any{map[string]any{"containerPort": 8080}},
					"readinessProbe": map[string]any{"tcpSocket": map[string]any{"port": 8080}, "periodSeconds": 2},
				}},
			},
		},
		{
			"apiVersion": "v1", "kind": "Service",
			"metadata": map[string]any{"name": sinkName, "namespace": ns},
			"spec": map[string]any{
				"selector": map[string]any{"app": sinkName},
				"ports":    []any{map[string]any{"port": 8080, "targetPort": 8080}},
			},
		},
	}
	_, _ = runE(60*time.Second, "kubectl", "-n", ns, "delete", "pod", sinkName, "--ignore-not-found", "--wait=true")
	restrictPod(objs[0]["spec"].(map[string]any)) // team namespaces enforce "restricted" (WP-18)
	for i, o := range objs {
		b, _ := json.Marshal(o)
		f := filepath.Join(t.TempDir(), fmt.Sprintf("sink-%d.json", i))
		if err := os.WriteFile(f, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := runE(30*time.Second, "kubectl", "apply", "-f", f); err != nil {
			t.Fatalf("sink: %v %s", err, out)
		}
	}
	t.Cleanup(func() {
		_, _ = runE(60*time.Second, "kubectl", "-n", ns, "delete", "pod,service", sinkName, "--ignore-not-found")
	})
	if out, err := runE(3*time.Minute, "kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/"+sinkName, "--timeout=150s"); err != nil {
		t.Fatalf("sink not ready: %v %s", err, out)
	}
	return &sink{ns: ns}
}

func (s *sink) exec(t *testing.T, script string) string {
	t.Helper()
	out, err := runE(30*time.Second, "kubectl", "-n", s.ns, "exec", sinkName, "--", "node", "-e", script)
	if err != nil {
		t.Fatalf("sink exec: %v %s", err, out)
	}
	return strings.TrimSpace(out)
}

func (s *sink) put(t *testing.T, v string) {
	t.Helper()
	s.exec(t, `fetch("http://127.0.0.1:8080/marker", {method: "PUT", body: `+strconv.Quote(v)+`}).then((r) => console.log(r.status))`)
}

func (s *sink) get(t *testing.T) (string, time.Time) {
	t.Helper()
	out := s.exec(t, `fetch("http://127.0.0.1:8080/marker").then((r) => r.text()).then(console.log)`)
	var v struct {
		Value string `json:"value"`
		At    int64  `json:"at"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("sink answered %q: %v", out, err)
	}
	return v.Value, time.UnixMilli(v.At)
}

// firstPodCreated is when the earliest app pod of release was created.
func firstPodCreated(t *testing.T, ns, release string) time.Time {
	t.Helper()
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/release="+release,
		"-o", `jsonpath={range .items[*]}{.metadata.ownerReferences[0].kind} {.metadata.creationTimestamp}{"\n"}{end}`)
	if err != nil {
		t.Fatalf("pods of %s: %v %s", release, err, out)
	}
	var first time.Time
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		kind, ts, ok := strings.Cut(line, " ")
		// The pre-deploy Job's pod carries the release label too.
		if !ok || kind == "Job" {
			continue
		}
		c, err := time.Parse(time.RFC3339, ts)
		if err == nil && (first.IsZero() || c.Before(first)) {
			first = c
		}
	}
	if first.IsZero() {
		t.Logf("no app pod of %s found: %q", release, out)
	}
	return first
}

// --------------------------------------------------------- static split

var gateStaticRE = regexp.MustCompile(`(?:src|href)="(/_next/static/[^"]+\.js)"`)

// checkStaticSplit: the release's HTTPRoute sends /_next/static and the
// public files to ployd-edge and the rest to the app, and both answer.
func checkStaticSplit(t *testing.T, ns, projectID string, client *http.Client, base string) {
	t.Helper()
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "httproute", "-l", "ployd.dev/project="+projectID, "-o", "json")
	if err != nil {
		t.Fatalf("httproutes: %v %s", err, out)
	}
	var routes struct {
		Items []struct {
			Spec struct {
				Rules []struct {
					Matches []struct {
						Path struct {
							Type, Value string
						} `json:"path"`
					} `json:"matches"`
					BackendRefs []struct {
						Name string `json:"name"`
					} `json:"backendRefs"`
				} `json:"rules"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &routes); err != nil {
		t.Fatal(err)
	}
	toEdge := map[string]bool{}
	toApp := false
	for _, r := range routes.Items {
		for _, rule := range r.Spec.Rules {
			edge := false
			for _, b := range rule.BackendRefs {
				if strings.Contains(b.Name, "ployd-edge") {
					edge = true
				}
			}
			for _, m := range rule.Matches {
				if edge {
					toEdge[m.Path.Value] = true
				} else if m.Path.Value == "/" || m.Path.Value == "" {
					toApp = true
				}
			}
			if !edge && len(rule.Matches) == 0 {
				toApp = true
			}
		}
	}
	staticOnEdge, publicOnEdge := false, false
	for v := range toEdge {
		if strings.HasPrefix(v, "/_next/static") {
			staticOnEdge = true
		}
		if v == "/"+strings.TrimPrefix(gen.PublicFile, "public/") {
			publicOnEdge = true
		}
	}
	if !staticOnEdge || !publicOnEdge || !toApp {
		t.Errorf("HTTPRoute rules: to ployd-edge %v (want /_next/static and /%s), the rest to the app %v",
			toEdge, strings.TrimPrefix(gen.PublicFile, "public/"), toApp)
	}

	page := fetch(t, client, http.MethodGet, base+"/", gateCookie, nil, nil)
	if page.code != http.StatusOK {
		t.Fatalf("GET / with the cookie: %d %.300s", page.code, page.body)
	}
	m := gateStaticRE.FindStringSubmatch(page.body)
	if m == nil {
		t.Fatalf("no /_next/static script in the page:\n%.2000s", page.body)
	}
	asset := fetch(t, client, http.MethodGet, base+m[1], "", nil, nil)
	if asset.code != http.StatusOK || len(asset.body) == 0 {
		t.Errorf("GET %s: %d (%d bytes)", m[1], asset.code, len(asset.body))
	}
	pub := fetch(t, client, http.MethodGet, base+"/"+strings.TrimPrefix(gen.PublicFile, "public/"), "", nil, nil)
	if pub.code != http.StatusOK || pub.body != gen.PublicText {
		t.Errorf("GET the public file: %d %q", pub.code, pub.body)
	}
}

// ------------------------------------------------------------- routes

type answer struct {
	code     int
	body     string
	location string
}

// fetch sends one request without following redirects.
func fetch(t *testing.T, client *http.Client, method, url, cookie string, hdr map[string]string, body []byte) answer {
	t.Helper()
	a, err := tryFetch(client, method, url, cookie, hdr, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return a
}

func tryFetch(client *http.Client, method, url, cookie string, hdr map[string]string, body []byte) (answer, error) {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return answer{}, err
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		resp, err = c.Do(req)
		if err == nil || attempt == 2 {
			break
		}
		time.Sleep(time.Second)
		if body != nil {
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return answer{code: resp.StatusCode, body: string(b), location: resp.Header.Get("Location")}, nil
}

// routeCheck is one request and the status it must get.
type routeCheck struct {
	name, method, path, cookie string
	hdr                        map[string]string
	body                       []byte
	want                       int
	// check looks at a 2xx body.
	check func(body string) error
}

var dynSegRE = regexp.MustCompile(`\[[^\]]+\]`)

func hmacSigned(secret string, body []byte) map[string]string {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + ts + ":" + string(body)))
	return map[string]string{"x-signature-timestamp": ts, "x-signature": "v0=" + hex.EncodeToString(mac.Sum(nil))}
}

// routeChecks lists, for every route handler of the fixture, the request
// without credentials and with them, and its pages.
func routeChecks(t *testing.T, files fs.FS, sec gateSecrets, marker string) []routeCheck {
	t.Helper()
	pptx, err := fs.ReadFile(files, "lib/assets/sample.pptx")
	if err != nil {
		t.Fatal(err)
	}
	pptxSum := sha256.Sum256(pptx)
	waitUntil := map[string]gen.WaitUntilRoute{}
	for _, w := range gen.NextAppWaitUntil {
		waitUntil["/"+dynSegRE.ReplaceAllString(w.Dir, "gate-1")] = w
	}
	var cs []routeCheck
	n := 0
	err = fs.WalkDir(files, "app", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, "/route.ts") {
			return err
		}
		n++
		src, _ := fs.ReadFile(files, p)
		path := "/" + dynSegRE.ReplaceAllString(strings.TrimSuffix(strings.TrimPrefix(p, "app/"), "/route.ts"), "gate-1")
		add := func(c routeCheck) {
			c.path = path
			if c.method == "" {
				c.method = http.MethodGet
			}
			cs = append(cs, c)
		}
		jsonOK := func(body string) error {
			if !json.Valid([]byte(body)) {
				return fmt.Errorf("not JSON: %.200s", body)
			}
			return nil
		}
		switch {
		case path == "/api/health":
			add(routeCheck{name: "public", want: 200, check: func(b string) error {
				if !strings.Contains(b, marker) {
					return fmt.Errorf("no marker: %.200s", b)
				}
				return nil
			}})
		case strings.HasPrefix(path, "/api/cron/"):
			add(routeCheck{name: "no secret", want: 401})
			add(routeCheck{name: "wrong secret", hdr: map[string]string{"Authorization": "Bearer nope"}, want: 401})
			add(routeCheck{name: "CRON_SECRET", hdr: map[string]string{"Authorization": "Bearer " + sec.cron}, want: 200, check: jsonOK})
		case waitUntil[path].Dir != "":
			w := waitUntil[path]
			body := []byte(`{"delayMs":0}`)
			queued := func(b string) error {
				if !strings.Contains(b, `"queued"`) {
					return fmt.Errorf("not queued: %.200s", b)
				}
				return nil
			}
			add(routeCheck{name: "unauthenticated", method: http.MethodPost, body: body, want: 401})
			ok := routeCheck{name: w.Auth + " via " + w.Pkg, method: http.MethodPost, body: body, want: 200, check: queued}
			switch w.Auth {
			case "signature":
				ok.hdr = hmacSigned(sec.signing, body)
			case "secret":
				ok.hdr = map[string]string{"x-webhook-secret": sec.webhook}
			case "bearer":
				ok.hdr = map[string]string{"Authorization": "Bearer " + sec.token}
			case "session":
				ok.cookie = gateCookie
			}
			add(ok)
		case strings.HasPrefix(path, "/api/auth/"):
			add(routeCheck{name: "public", want: 200, check: jsonOK})
		case path == "/api/files/sample":
			add(routeCheck{name: "no cookie", want: 401})
			add(routeCheck{name: "the .pptx", cookie: gateCookie, want: 200, check: func(b string) error {
				var file struct {
					Bytes  int    `json:"bytes"`
					Zip    bool   `json:"zip"`
					SHA256 string `json:"sha256"`
				}
				if err := json.Unmarshal([]byte(b), &file); err != nil {
					return err
				}
				if !file.Zip || file.Bytes != len(pptx) || file.SHA256 != hex.EncodeToString(pptxSum[:]) {
					return fmt.Errorf("file %+v, want the bundled %d-byte file", file, len(pptx))
				}
				return nil
			}})
		default:
			// Behind the middleware, or a route that checks the cookie
			// itself (items, sessions): the same answer either way.
			add(routeCheck{name: "no cookie", want: 401})
			add(routeCheck{name: "cookie", cookie: gateCookie, want: 200, check: jsonOK})
			if strings.Contains(string(src), "export async function POST") {
				add(routeCheck{name: "POST with cookie", method: http.MethodPost, cookie: gateCookie, body: []byte(`{"a":1}`), want: 200, check: jsonOK})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != gen.NextAppRouteCount {
		t.Fatalf("%d route handlers in the fixture, want %d", n, gen.NextAppRouteCount)
	}
	// Pages: behind the middleware (a redirect to /login without the
	// cookie), and the login page itself.
	pages := []string{"/"}
	for _, s := range gen.NextAppSections {
		pages = append(pages, "/sections/"+s)
	}
	for _, pg := range pages {
		cs = append(cs,
			routeCheck{name: "page, no cookie", method: http.MethodGet, path: pg, want: http.StatusTemporaryRedirect},
			routeCheck{name: "page", method: http.MethodGet, path: pg, cookie: gateCookie, want: 200, check: func(b string) error {
				if !strings.Contains(b, marker) {
					return fmt.Errorf("no marker in the page")
				}
				return nil
			}})
	}
	cs = append(cs, routeCheck{name: "login page", method: http.MethodGet, path: "/login", want: 200})
	return cs
}

func checkEveryRoute(t *testing.T, client *http.Client, base string, files fs.FS, sec gateSecrets, marker string) {
	cs := routeChecks(t, files, sec, marker)
	var (
		mu   sync.Mutex
		errs []string
		wg   sync.WaitGroup
	)
	work := make(chan routeCheck)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range work {
				a, err := tryFetch(client, c.method, base+c.path, c.cookie, c.hdr, c.body)
				var msg string
				switch {
				case err != nil:
					msg = err.Error()
				case a.code != c.want:
					msg = fmt.Sprintf("%d, want %d: %.200s", a.code, c.want, a.body)
				case a.code == http.StatusTemporaryRedirect && !strings.Contains(a.location, "/login"):
					msg = "redirected to " + a.location + ", want /login"
				case c.check != nil:
					if e := c.check(a.body); e != nil {
						msg = e.Error()
					}
				}
				if msg != "" {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("%s %s (%s): %s", c.method, c.path, c.name, msg))
					mu.Unlock()
				}
			}
		}()
	}
	for _, c := range cs {
		work <- c
	}
	close(work)
	wg.Wait()
	sort.Strings(errs)
	for _, e := range errs {
		t.Error(e)
	}
	t.Logf("%d requests over %d route handlers and %d pages; %d wrong", len(cs), gen.NextAppRouteCount, len(gen.NextAppSections)+2, len(errs))
}

// ---------------------------------------------------------------- jobs

type apiJob struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Schedule      string `json:"schedule"`
	Path          string `json:"path"`
	DefinedInRepo bool   `json:"definedInRepo"`
	Enabled       bool   `json:"enabled"`
}

type apiJobRun struct {
	ID         string     `json:"id"`
	JobID      string     `json:"jobId"`
	Status     string     `json:"status"`
	Trigger    string     `json:"trigger"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	DurationMs int64      `json:"durationMs"`
	HTTPStatus int        `json:"httpStatus"`
}

func listGateJobs(t *testing.T, api *apiClient, projectID string) map[string]apiJob {
	t.Helper()
	var list struct {
		Items []apiJob `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/projects/"+projectID+"/jobs", nil, &list)
	out := map[string]apiJob{}
	for _, j := range list.Items {
		out[j.Name] = j
	}
	return out
}

func jobRuns(t *testing.T, api *apiClient, jobID string) []apiJobRun {
	t.Helper()
	var list struct {
		Items []apiJobRun `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/jobs/"+jobID+"/runs?limit=100", nil, &list)
	return list.Items
}

func runJobNow(t *testing.T, api *apiClient, jobID string) apiJobRun {
	t.Helper()
	var r apiJobRun
	api.must(t, http.StatusAccepted, http.MethodPost, "/api/v1/jobs/"+jobID+"/runs", nil, &r)
	return r
}

func waitRunDone(t *testing.T, api *apiClient, runID string, within time.Duration) apiJobRun {
	t.Helper()
	var r apiJobRun
	waitFor(t, within, "job run "+runID+" to finish", func() error {
		api.must(t, http.StatusOK, http.MethodGet, "/api/v1/job-runs/"+runID, nil, &r)
		if r.Status == "running" {
			return fmt.Errorf("running")
		}
		return nil
	})
	return r
}

// ensureJob creates a dashboard-defined job, or finds it on a re-run.
func ensureJob(t *testing.T, api *apiClient, projectID string, body map[string]any) apiJob {
	t.Helper()
	var j apiJob
	code, b, err := api.do(http.MethodPost, "/api/v1/projects/"+projectID+"/jobs", body, &j)
	switch {
	case err == nil && code == http.StatusCreated:
		return j
	case err == nil && code == http.StatusConflict:
		j = listGateJobs(t, api, projectID)[body["name"].(string)]
		api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/jobs/"+j.ID, map[string]any{
			"schedule": body["schedule"], "path": body["path"], "enabled": true,
		}, &j)
		return j
	}
	t.Fatalf("create job %v: %d %v\n%s", body["name"], code, err, b)
	return j
}

// checkJobs returns when the repo's jobs were first seen.
func checkJobs(t *testing.T, api *apiClient, projectID string) time.Time {
	var seen time.Time
	var jobs map[string]apiJob
	waitFor(t, 2*time.Minute, "the 10 jobs from ployd.toml", func() error {
		jobs = listGateJobs(t, api, projectID)
		n := 0
		for _, c := range gen.NextAppCrons {
			if j, ok := jobs[c.Name]; ok && j.DefinedInRepo {
				n++
			}
		}
		if n != len(gen.NextAppCrons) {
			return fmt.Errorf("%d of %d jobs: %v", n, len(gen.NextAppCrons), jobs)
		}
		return nil
	})
	seen = time.Now()
	for _, c := range gen.NextAppCrons {
		j := jobs[c.Name]
		if j.Type != "http" || j.Schedule != c.Schedule || j.Path != c.Path || !j.Enabled {
			t.Errorf("job %s: %+v, want an enabled http job %q on %s", c.Name, j, c.Schedule, c.Path)
		}
	}
	// A repo-defined job cannot be edited from the API.
	if code, b, _ := api.do(http.MethodPatch, "/api/v1/jobs/"+jobs["cache-refresh"].ID, map[string]any{"schedule": "* * * * *"}, nil); code/100 == 2 {
		t.Errorf("a ployd.toml job was edited through the API: %d %s", code, b)
	}

	// Run now: the cron route answers 200 only to Bearer CRON_SECRET.
	r := runJobNow(t, api, jobs["queue-poll"].ID)
	if r.Trigger != "manual" {
		t.Errorf("run now: trigger %q, want manual", r.Trigger)
	}
	r = waitRunDone(t, api, r.ID, 2*time.Minute)
	if r.Status != "succeeded" || r.HTTPStatus != http.StatusOK {
		t.Errorf("queue-poll run now: %+v, want succeeded with HTTP 200 (the route refuses anything but Bearer CRON_SECRET)", r)
	}

	// A one-minute job whose run takes 45 s: it runs on schedule, a run
	// asked for while it is going is skipped, never overlapped.
	slow := ensureJob(t, api, projectID, map[string]any{
		"name": "gate-every-minute", "type": "http", "schedule": "* * * * *",
		"path": "/api/cron/feed-poll?holdMs=45000", "timeoutSeconds": 60,
	})
	t.Cleanup(func() { _, _, _ = api.do(http.MethodDelete, "/api/v1/jobs/"+slow.ID, nil, nil) })
	var first apiJobRun
	waitFor(t, 3*time.Minute, "gate-every-minute's first scheduled run", func() error {
		for _, r := range jobRuns(t, api, slow.ID) {
			if r.Trigger == "schedule" && r.Status == "running" {
				first = r
				return nil
			}
		}
		return fmt.Errorf("no scheduled run in progress")
	})
	skipped := runJobNow(t, api, slow.ID)
	if skipped.Status != "skipped_overlap" {
		t.Errorf("run now during a scheduled run: %+v, want skipped_overlap", skipped)
	}
	r = waitRunDone(t, api, first.ID, 2*time.Minute)
	if r.Status != "succeeded" || r.HTTPStatus != http.StatusOK || r.DurationMs < 40_000 {
		t.Errorf("the scheduled run: %+v, want succeeded, HTTP 200, about 45 s", r)
	}
	waitFor(t, 3*time.Minute, "a second scheduled run of gate-every-minute", func() error {
		n := 0
		for _, r := range jobRuns(t, api, slow.ID) {
			if r.Trigger == "schedule" && r.Status == "succeeded" {
				n++
			}
		}
		if n < 2 {
			return fmt.Errorf("%d finished scheduled runs", n)
		}
		return nil
	})
	// No two runs that ran overlap.
	runs := jobRuns(t, api, slow.ID)
	var ran []apiJobRun
	for _, r := range runs {
		if r.Status != "skipped_overlap" && r.FinishedAt != nil {
			ran = append(ran, r)
		}
	}
	sort.Slice(ran, func(i, j int) bool { return ran[i].StartedAt.Before(ran[j].StartedAt) })
	for i := 1; i < len(ran); i++ {
		if ran[i].StartedAt.Before(*ran[i-1].FinishedAt) {
			t.Errorf("runs overlap: %+v and %+v", ran[i-1], ran[i])
		}
	}
	// Each finished run is a job.run.finished event.
	waitFor(t, time.Minute, "job.run.finished events of gate-every-minute", func() error {
		for _, e := range listEvents(t, api, projectID, "job.run.finished") {
			if e.Data["jobId"] == slow.ID {
				return nil
			}
		}
		return fmt.Errorf("none yet")
	})
	return seen
}

// ----------------------------------------------------------- waitUntil

// podLogs follows the logs of every running pod of a release until each
// container exits.
type podLogs struct {
	mu   sync.Mutex
	buf  strings.Builder
	wg   sync.WaitGroup
	cmds []*exec.Cmd
}

func followRelease(t *testing.T, ns, release string) (*podLogs, []string) {
	t.Helper()
	out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/release="+release,
		"--field-selector=status.phase=Running", "-o", "name")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("running pods of %s: %v %q", release, err, out)
	}
	pods := strings.Fields(out)
	l := &podLogs{}
	for _, pod := range pods {
		cmd := exec.Command("kubectl", "-n", ns, "logs", "-f", "--since=10s", "--all-containers", "--prefix", pod)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = cmd.Stdout
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		l.cmds = append(l.cmds, cmd)
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			sc := bufio.NewScanner(stdout)
			for sc.Scan() {
				l.mu.Lock()
				l.buf.WriteString(sc.Text() + "\n")
				l.mu.Unlock()
			}
			_ = cmd.Wait()
		}()
	}
	t.Cleanup(func() {
		for _, c := range l.cmds {
			if c.Process != nil {
				_ = c.Process.Kill()
			}
		}
	})
	time.Sleep(3 * time.Second) // the streams are attached
	return l, pods
}

func (l *podLogs) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func checkWaitUntilAcrossRedeploy(t *testing.T, api *apiClient, gh *forward, client *http.Client, base, ns, projectID, envID, current string, sec gateSecrets) {
	// The release to roll back to: any earlier one (a rollback reuses its
	// image, so the redeploy starts at once, without a build).
	var rels struct {
		Items []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/environments/"+envID+"/releases?limit=20", nil, &rels)
	var target string
	for _, r := range rels.Items {
		if r.ID != current && !r.Current {
			target = r.ID
			break
		}
	}
	if target == "" {
		// Creating the project built nothing: deploy once more, then roll
		// back to the gate's release.
		sha := fakePush(t, gh, map[string]any{
			"repo": gateRepo, "branch": "main", "message": "Phase 1 gate: a second release",
			"files": map[string]string{"lib/marker.ts": "// SPDX-License-Identifier: AGPL-3.0-only\nexport const marker = \"next-app-shape marker gate-second\";\n"},
		})
		waitForBuildWithin(t, api, projectID, sha, gateBuildTimeout)
		waitFor(t, serveTimeout, "the second release to serve", func() error {
			h, err := getHealth(client, base)
			if err == nil && h.Marker != "next-app-shape marker gate-second" {
				err = fmt.Errorf("marker %q", h.Marker)
			}
			return err
		})
		target, current = current, productionEnv(t, api, projectID).CurrentReleaseID
	}
	// A rollback pauses auto-deploy (UC1); resume it afterwards.
	t.Cleanup(func() {
		_, _, _ = api.do(http.MethodPut, "/api/v1/projects/"+projectID+"/auto-deploy", map[string]any{"paused": false}, nil)
	})

	logs, pods := followRelease(t, ns, current)
	body := []byte(fmt.Sprintf(`{"delayMs":%d}`, gateBackgroundMs))
	// The route switched to @ployd/functions, and an unmodified
	// @vercel/functions route.
	submit := fetch(t, client, http.MethodPost, base+"/api/tasks/submit", gateCookie, nil, body)
	synced := fetch(t, client, http.MethodPost, base+"/api/integrations/items/gate-1/sync", "",
		map[string]string{"Authorization": "Bearer " + sec.token}, body)
	answered := time.Now()
	for name, a := range map[string]answer{"submit (@ployd/functions)": submit, "sync (@vercel/functions)": synced} {
		if a.code != http.StatusOK || !strings.Contains(a.body, `"queued"`) {
			t.Fatalf("%s: %d %.300s", name, a.code, a.body)
		}
	}
	time.Sleep(time.Until(answered.Add(time.Second)))
	var rb struct {
		ID string `json:"id"`
	}
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/environments/"+envID+"/rollback", map[string]any{"releaseId": target}, &rb)
	t.Logf("redeploy (rollback to %s as %s) started %s after the response; pods %v", target, rb.ID, time.Since(answered).Round(100*time.Millisecond), pods)

	// The old pods go: replaced, drained, stopped. Their logs must hold
	// both tasks' finish line.
	var terminating time.Time
	waitFor(t, 6*time.Minute, "the old release's pods to stop", func() error {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "pods", "-l", "ployd.dev/release="+current,
			"-o", `jsonpath={range .items[*]}{.metadata.name} {.metadata.deletionTimestamp} {.status.phase}{"\n"}{end}`)
		live := 0
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			f := strings.Fields(line)
			if len(f) == 0 {
				continue
			}
			if len(f) == 3 && terminating.IsZero() {
				terminating = time.Now()
			}
			if f[len(f)-1] == "Running" || f[len(f)-1] == "Pending" {
				live++
			}
		}
		if live > 0 {
			return fmt.Errorf("%d pods of %s still up: %s", live, current, out)
		}
		return nil
	})
	done := make(chan struct{})
	go func() { logs.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Log("a log stream did not end with its pod")
	}
	text := logs.text()
	for _, kind := range []string{"submit", "sync"} {
		line := fmt.Sprintf("[background] %s finished after %d ms", kind, gateBackgroundMs)
		if !strings.Contains(text, line) {
			t.Errorf("the old pods stopped without %q: the waitUntil work was cut off\n%s", line, text)
		}
	}
	if !terminating.IsZero() {
		t.Logf("the old pods were terminating %s after the response (the work needed %d s)",
			terminating.Sub(answered).Round(time.Second), gateBackgroundMs/1000)
	}
	// The redeployed release serves.
	waitFor(t, serveTimeout, "the redeployed release to serve", func() error {
		e := productionEnv(t, api, projectID)
		if e.CurrentReleaseID != rb.ID {
			return fmt.Errorf("current release %s, want %s", e.CurrentReleaseID, rb.ID)
		}
		_, err := getHealth(client, base)
		return err
	})
}
