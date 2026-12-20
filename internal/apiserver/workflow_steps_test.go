// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/egress"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/workflows"
)

// TestWorkflowStepLibrary is the WP-25 b acceptance on a real River client:
// a webhook -> JSONata filter -> Slack workflow runs end to end, a failing
// Slack step is tried 4 times (3 retries), and a workflow with branch,
// for_each, transform, javascript and a delay runs to the end; a ployd step
// cannot reach another team's project.
func TestWorkflowStepLibrary(t *testing.T) {
	var mu sync.Mutex
	var posts []string
	slackHits := 0
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/down" {
			slackHits++
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		posts = append(posts, string(b))
	}))
	defer slack.Close()

	ctx, cancel := context.WithCancel(context.Background())
	var eng *workflows.Engine
	var sched *jobs.Scheduler
	var reg *workflows.Registry
	e := newEnvWith(t, func(c *apiserver.Config) {
		if err := jobs.Migrate(ctx, c.Store); err != nil {
			t.Fatal(err)
		}
		reg = workflows.NewRegistry(egress.NewHTTPClient(egress.New(egress.Policy{AllowHosts: []string{"127.0.0.1"}}), egress.ClientOptions{}))
		eng = workflows.New(workflows.Config{Store: c.Store, Registry: reg, Backoff: func(int) time.Duration { return 20 * time.Millisecond }})
		var err error
		sched, err = jobs.New(jobs.Config{Store: c.Store, Runner: &jobs.Runner{Store: c.Store}, Register: eng.Register, Poll: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		eng.SetClient(sched.Client())
		c.Workflows = eng
	})
	reg.Configure(workflows.Integrations{Platform: e.api.WorkflowPlatform()})
	done := make(chan struct{}, 2)
	go func() { _ = sched.Run(ctx); done <- struct{}{} }()
	go func() { _ = eng.Run(ctx); done <- struct{}{} }()
	t.Cleanup(func() { cancel(); <-done; <-done })

	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	create := func(name string, trig workflows.Trigger, secrets map[string]string, steps ...workflows.Step) apiv1.Workflow {
		t.Helper()
		var in apiv1.WorkflowInput
		mustUnmarshal(t, mustJSON(map[string]any{"name": name, "enabled": true, "trigger": trig, "steps": steps, "secrets": secrets}), &in)
		var wf apiv1.Workflow
		if code, b := alice.do("POST", "/teams/"+team.Id+"/workflows", in, &wf); code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", name, code, b)
		}
		return wf
	}
	runAndWait := func(wf apiv1.Workflow, body any) apiv1.WorkflowRun {
		t.Helper()
		var run apiv1.WorkflowRun
		if code, b := alice.do("POST", "/workflows/"+wf.Id+"/runs", body, &run); code != http.StatusAccepted {
			t.Fatalf("run: %d %s", code, b)
		}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if code, b := alice.do("GET", "/workflow-runs/"+run.Id, nil, &run); code != http.StatusOK {
				t.Fatalf("get run: %d %s", code, b)
			}
			if run.Status != "running" {
				return run
			}
		}
		t.Fatalf("run %s never finished", run.Id)
		return run
	}

	// webhook -> filter -> Slack; the webhook URL is a secret.
	chat := create("alert-to-chat", workflows.Trigger{Type: workflows.TriggerManual}, map[string]string{"SLACK": slack.URL + "/hook/s3cr3t"},
		workflows.Step{ID: "gate", Type: "filter", Input: map[string]any{"condition": `trigger.body.status = "failed"`}},
		workflows.Step{ID: "say", Type: "slack", Input: map[string]any{"url": "{{secrets.SLACK}}", "text": "{{trigger.body.name}} failed"}})
	if run := runAndWait(chat, map[string]any{"status": "ok", "name": "api"}); run.Status != "filtered" {
		t.Fatalf("filtered: %+v", run)
	}
	run := runAndWait(chat, map[string]any{"status": "failed", "name": "api"})
	mu.Lock()
	got := append([]string(nil), posts...)
	mu.Unlock()
	if run.Status != "succeeded" || len(got) != 1 || got[0] != `{"text":"api failed"}` {
		t.Fatalf("webhook -> filter -> slack: %+v %q", run, got)
	}
	if code, b := alice.do("GET", "/workflow-runs/"+run.Id, nil, nil); code != http.StatusOK || strings.Contains(string(b), "s3cr3t") {
		t.Fatalf("history leaks the slack url: %d %s", code, b)
	}

	// A failing step retries 3 times.
	down := create("slack-down", workflows.Trigger{Type: workflows.TriggerManual}, map[string]string{"SLACK": slack.URL + "/down"},
		workflows.Step{ID: "say", Type: "slack", Input: map[string]any{"url": "{{secrets.SLACK}}", "text": "x"}})
	run = runAndWait(down, map[string]any{})
	mu.Lock()
	hits := slackHits
	mu.Unlock()
	if run.Status != "failed" || hits != 4 || len(*run.Attempts) != 4 {
		t.Fatalf("failing slack: %+v (hits %d)", run, hits)
	}

	// Branch, for_each, transform, javascript and delay in one run.
	nest := func(id, typ string, in map[string]any) map[string]any {
		return map[string]any{"id": id, "type": typ, "input": in}
	}
	flow := create("flow", workflows.Trigger{Type: workflows.TriggerManual}, nil,
		workflows.Step{ID: "total", Type: "transform", Input: map[string]any{"expression": `$sum(trigger.body.prices)`}},
		workflows.Step{ID: "calc", Type: "javascript", Input: map[string]any{"code": `return input.n * 2`, "input": map[string]any{"n": "{{steps.total.output.result}}"}}},
		workflows.Step{ID: "wait", Type: "delay", Input: map[string]any{"seconds": 1}},
		workflows.Step{ID: "each", Type: "for_each", Input: map[string]any{"items": "{{trigger.body.prices}}",
			"steps": []any{nest("fx", "javascript", map[string]any{"code": `return input.p + 1`, "input": map[string]any{"p": "{{item}}"}})}}},
		workflows.Step{ID: "big", Type: "branch", Input: map[string]any{"condition": `steps.calc.output.result > 10`,
			"then": []any{nest("yes", "transform", map[string]any{"expression": `"big"`})},
			"else": []any{nest("no", "transform", map[string]any{"expression": `"small"`})}}})
	start := time.Now()
	run = runAndWait(flow, map[string]any{"prices": []any{3, 4, 5}})
	if run.Status != "succeeded" || time.Since(start) < time.Second || run.Output == nil || (*run.Output)["matched"] != true {
		t.Fatalf("flow: %+v\nerror: %v\nattempts: %s", run, run.Error, mustJSON(run.Attempts))
	}
	var each, calc *apiv1.WorkflowStepAttempt
	for i, a := range *run.Attempts {
		switch a.Step {
		case "each":
			each = &(*run.Attempts)[i]
		case "calc":
			calc = &(*run.Attempts)[i]
		}
	}
	if calc == nil || (*calc.Output)["result"] != float64(24) || each == nil || (*each.Output)["count"] != float64(3) {
		t.Fatalf("flow outputs: %+v %+v", calc, each)
	}

	// A ployd step reaches only the workflow's own team.
	f := e.fixture()
	deploy := create("deploy-other", workflows.Trigger{Type: workflows.TriggerManual}, nil,
		workflows.Step{ID: "go", Type: "ployd", Input: map[string]any{"action": "deploy", "projectId": f.project.ID}})
	run = runAndWait(deploy, map[string]any{})
	if run.Status != "failed" || len(*run.Attempts) != 1 || !strings.Contains(*run.Error, "not found in this workflow's team") {
		t.Fatalf("foreign project: %+v", run)
	}
	rb := create("rollback-other", workflows.Trigger{Type: workflows.TriggerManual}, nil,
		workflows.Step{ID: "go", Type: "ployd", Input: map[string]any{"action": "rollback", "environmentId": f.env.ID, "releaseId": f.release.ID}})
	if run = runAndWait(rb, map[string]any{}); run.Status != "failed" || !strings.Contains(*run.Error, "not found in this workflow's team") {
		t.Fatalf("foreign environment: %+v", run)
	}
}
