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

// WP-30: the pre-deploy command on kind (TestPreDeployCommand).
//
// The Express fixture gets a `[deploy] pre` that leaves an effect the new
// release's first request must see. A pre pod and the app pods never share
// a filesystem, so the effect is external, as a migration's would be: the
// command POSTs "<PRE_TOKEN>:<mark>" to a tiny HTTP sink (a stand-in for the
// app's database) that the test runs in the team namespace, where the
// namespace's NetworkPolicies let app pods reach it. PRE_TOKEN is a
// production runtime env var set through the API, so the value also proves
// the command ran with the production env. The server of the same commit
// refuses to start unless the sink holds its own mark (so it cannot start
// before the command ran) and answers /pre with what the sink holds now.
//
// Then a push whose pre command exits 4: the deploy is marked failed
// (deploy.failed, pre_deploy_failed; deploy.pre.finished carries the
// output), the environment stays on the first release and /pre still
// answers the first mark from the old pods.

const preSinkScript = `const http = require("node:http");
let value = "";
http.createServer((req, res) => {
  if (req.method === "POST") {
    let b = ""; req.on("data", (c) => b += c); req.on("end", () => { value = b; res.end("ok"); });
    return;
  }
  res.end(value);
}).listen(8080, () => console.log("sink listening"));`

// sinkFetch retries for 30 s: kindnet programs a new pod's NetworkPolicy a
// moment after the pod starts (see TestBuildPodNetworkIsolation).
const sinkFetch = `const sinkFetch = async (opts) => {
  for (let i = 0; ; i++) {
    try { const r = await fetch("http://pre-sink/", opts); if (r.ok) return await r.text(); throw new Error("status " + r.status); }
    catch (e) { if (i >= 30) throw e; await new Promise((ok) => setTimeout(ok, 1000)); }
  }
};
`

const preScript = sinkFetch + `const mark = %q;
await sinkFetch({ method: "POST", body: process.env.PRE_TOKEN + ":" + mark });
console.log("e2e pre: wrote " + mark + " for " + process.env.PLOYD_RELEASE_ID);
`

const preServer = `// The WP-30 e2e variant of the Express fixture.
import express from "express";
` + sinkFetch + `const mark = %q;
const read = () => sinkFetch({});
const seen = await read();
if (!seen.endsWith(":" + mark)) {
  console.error("e2e: the pre-deploy command has not run for " + mark + " (sink holds " + JSON.stringify(seen) + ")");
  process.exit(1);
}
const app = express();
app.get("/healthz", (_req, res) => res.type("text").send("ok"));
app.get("/pre", async (_req, res) => res.type("text").send(await read()));
app.get("/", (_req, res) => res.type("text").send("pre-deploy fixture " + mark));
const port = Number(process.env.PORT || 3000);
const server = app.listen(port, () => console.log("listening on " + port));
process.on("SIGTERM", () => server.close(() => process.exit(0)));
`

func preToml(pre string) string {
	return fmt.Sprintf("[build]\nframework = \"node\"\n\n[server]\nport = 3000\nhealth_path = \"/healthz\"\n\n[deploy]\npre = %q\npre_timeout = \"3m\"\n", pre)
}

// startPreSink runs the sink (Pod + Service pre-sink) in ns.
func startPreSink(t *testing.T, ns string) {
	t.Helper()
	image := env("PLOYD_IMAGE_REPO", "ployd.local") + "/ployd-builder:" + env("PLOYD_IMAGE_TAG", "e2e")
	objs := []map[string]any{
		{"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": "pre-sink", "namespace": ns, "labels": map[string]any{"app": "ployd-e2e-pre-sink"}},
			"spec": map[string]any{
				"automountServiceAccountToken": false,
				"containers": []any{map[string]any{"name": "sink", "image": image, "imagePullPolicy": "IfNotPresent",
					"command": []any{"node", "-e", preSinkScript},
					"ports":   []any{map[string]any{"containerPort": 8080}}}},
			}},
		{"apiVersion": "v1", "kind": "Service",
			"metadata": map[string]any{"name": "pre-sink", "namespace": ns},
			"spec": map[string]any{"selector": map[string]any{"app": "ployd-e2e-pre-sink"},
				"ports": []any{map[string]any{"port": 80, "targetPort": 8080}}}},
	}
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
		_, _ = runE(60*time.Second, "kubectl", "-n", ns, "delete", "pod,svc", "pre-sink", "--ignore-not-found")
	})
	if out, err := runE(3*time.Minute, "kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod/pre-sink", "--timeout=170s"); err != nil {
		t.Fatalf("sink not ready: %v %s", err, out)
	}
}

type preEvent struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// eventsOf lists a project's events of one type, newest first.
func eventsOf(t *testing.T, api *apiClient, projectID, typ string) []preEvent {
	t.Helper()
	var list struct {
		Items []preEvent `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/events?project="+projectID+"&type="+typ+"&limit=50", nil, &list)
	return list.Items
}

func TestPreDeployCommand(t *testing.T) {
	if os.Getenv("PLOYD_E2E_PREDEPLOY") == "" {
		t.Skip("PLOYD_E2E_PREDEPLOY=1 runs it (CI job e2e-predeploy): two more server builds would not fit the main e2e job")
	}
	files := fixtures.ExpressApp()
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
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "jobs,pods,deploy,penv,prel", "-o", "wide")
			logs, _ := runE(30*time.Second, "kubectl", "-n", ns, "logs", "-l", "ployd.dev/component=pre-deploy", "--tail=50")
			dumpDiagnostics(t, "pre-deploy", append(extra, out, logs)...)
		}
		// Put the repository back as committed (without a push), so other
		// tests deploy the plain fixture.
		orig := map[string]any{"ployd.toml": nil, "server.js": nil, "pre.mjs": nil}
		for _, f := range []string{"ployd.toml", "server.js"} {
			b, _ := fs.ReadFile(files, f)
			orig[f] = string(b)
		}
		body, _ := json.Marshal(map[string]any{"repo": serverRepo, "branch": "main", "message": "Restore the fixture", "files": orig})
		if resp, err := http.Post("http://"+gh.addr()+"/__fake/commit", "application/json", strings.NewReader(string(body))); err == nil {
			_ = resp.Body.Close()
		}
	})

	startPreSink(t, ns)
	token := fmt.Sprintf("tok-%d", time.Now().UnixNano())
	code, b, err := api.do(http.MethodPost, "/api/v1/projects/"+p.ID+"/env-vars",
		map[string]any{"key": "PRE_TOKEN", "value": token, "kind": "runtime", "scope": "production"}, nil)
	if err != nil || code != http.StatusCreated {
		t.Fatalf("env var: %d %v %s", code, err, b)
	}

	// First push: the pre command writes the mark; the server of that commit
	// only starts once it is there, and its first request reads it.
	mark1 := fmt.Sprintf("m1-%d", time.Now().UnixNano())
	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main", "message": "Pre-deploy command",
		"files": map[string]string{"ployd.toml": preToml("node pre.mjs"), "pre.mjs": fmt.Sprintf(preScript, mark1),
			"server.js": fmt.Sprintf(preServer, mark1)}})
	lastBuild = waitForBuild(t, api, p.ID, sha)
	client := edgeClient(t)
	waitForPage(t, client, "https://"+host+"/", mark1)
	if page := waitForPage(t, client, "https://"+host+"/pre", mark1); page != token+":"+mark1 {
		t.Fatalf("/pre answered %q, want %q", page, token+":"+mark1)
	}
	envSel := "ployd.dev/project=" + p.ID
	phase := func() string {
		out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "environments.ployd.dev", "-l", envSel,
			"-o", `jsonpath={range .items[?(@.spec.kind=="production")]}{.status.phase}/{.status.currentRelease}{end}`)
		return strings.TrimSpace(out)
	}
	var good string
	waitFor(t, serveTimeout, "the environment to run the pre-deployed release", func() error {
		ph, rel, _ := strings.Cut(phase(), "/")
		if ph != "Running" || rel == "" {
			return fmt.Errorf("phase %q release %q", ph, rel)
		}
		good = rel
		return nil
	})
	goodID := strings.Replace(good, "-", "_", 1)
	var ok preEvent
	waitFor(t, time.Minute, "deploy.pre.finished for "+goodID, func() error {
		for _, e := range eventsOf(t, api, p.ID, "deploy.pre.finished") {
			if e.Data["releaseId"] == goodID {
				ok = e
				return nil
			}
		}
		return fmt.Errorf("not yet")
	})
	if ok.Data["status"] != "succeeded" || !strings.Contains(fmt.Sprint(ok.Data["log"]), "e2e pre: wrote "+mark1) ||
		strings.Contains(fmt.Sprint(ok.Data["log"]), token) || ok.Data["logKey"] != "logs/pre-"+goodID+".txt" {
		t.Fatalf("deploy.pre.finished: %v", ok.Data)
	}

	// Second push: the pre command fails. The deploy fails with its output
	// and the old release keeps serving.
	mark2 := fmt.Sprintf("m2-%d", time.Now().UnixNano())
	sha2 := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main", "message": "Failing pre-deploy command",
		"files": map[string]string{"ployd.toml": preToml("node pre.mjs"),
			"pre.mjs":   "console.error('e2e: this pre-deploy command fails on purpose');\nprocess.exit(4);\n",
			"server.js": fmt.Sprintf(preServer, mark2)}})
	lastBuild = waitForBuild(t, api, p.ID, sha2)
	waitFor(t, failTimeout, "the deploy to be marked failed by its pre-deploy command", func() error {
		ph, rel, _ := strings.Cut(phase(), "/")
		if ph != "Failed" {
			return fmt.Errorf("phase %q", ph)
		}
		if rel != good {
			t.Fatalf("current release moved to %s although the pre-deploy command failed", rel)
		}
		return nil
	})
	var failed preEvent
	for _, e := range eventsOf(t, api, p.ID, "deploy.failed") {
		if e.Data["reason"] == "pre_deploy_failed" {
			failed = e
			break
		}
	}
	if !strings.Contains(fmt.Sprint(failed.Data["message"]), "exited 4") ||
		!strings.Contains(fmt.Sprint(failed.Data["message"]), "fails on purpose") {
		t.Fatalf("deploy.failed: %+v", failed)
	}
	var pre preEvent
	for _, e := range eventsOf(t, api, p.ID, "deploy.pre.finished") {
		if e.Data["releaseId"] == failed.Data["releaseId"] {
			pre = e
		}
	}
	if pre.Data["status"] != "failed" || fmt.Sprint(pre.Data["exitCode"]) != "4" ||
		!strings.Contains(fmt.Sprint(pre.Data["log"]), "fails on purpose") {
		t.Fatalf("deploy.pre.finished of the failed release: %+v", pre)
	}
	// The old pods still serve, and the sink was not touched.
	resp, err := client.Get("https://" + host + "/pre")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != token+":"+mark1 {
		t.Fatalf("after the failed deploy: %d %q (want the first release's answer)", resp.StatusCode, body)
	}
}
