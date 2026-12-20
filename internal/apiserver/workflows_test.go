// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/egress"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/workflows"
)

// TestWorkflows runs the engine end to end through the API on a real River
// client: webhook (HMAC) -> filter -> http to an httptest server, a filter
// that stops the run, a failing step that is tried 4 times (3 retries)
// with every attempt in the run history, secrets redacted, and an event
// trigger.
func TestWorkflows(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	var lastAuth, lastBody string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits[r.URL.Path]++
		lastAuth, lastBody = r.Header.Get("Authorization"), string(b)
		mu.Unlock()
		if r.URL.Path == "/fail" {
			http.Error(w, "boom "+r.Header.Get("Authorization"), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer app.Close()
	count := func(path string) int { mu.Lock(); defer mu.Unlock(); return hits[path] }

	ctx, cancel := context.WithCancel(context.Background())
	var eng *workflows.Engine
	var sched *jobs.Scheduler
	e := newEnvWith(t, func(c *apiserver.Config) {
		if err := jobs.Migrate(ctx, c.Store); err != nil {
			t.Fatal(err)
		}
		eng = workflows.New(workflows.Config{Store: c.Store, Backoff: func(int) time.Duration { return 20 * time.Millisecond },
			Registry: workflows.NewRegistry(egress.NewHTTPClient(
				egress.New(egress.Policy{AllowHosts: []string{"127.0.0.1"}}), egress.ClientOptions{}))})
		var err error
		sched, err = jobs.New(jobs.Config{Store: c.Store, Runner: &jobs.Runner{Store: c.Store}, Register: eng.Register,
			Poll: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		eng.SetClient(sched.Client())
		c.Workflows = eng
	})
	done := make(chan struct{}, 2)
	go func() { _ = sched.Run(ctx); done <- struct{}{} }()
	go func() { _ = eng.Run(ctx); done <- struct{}{} }()
	t.Cleanup(func() { cancel(); <-done; <-done })

	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	base := "/teams/" + team.Id + "/workflows"

	post := workflows.Step{ID: "post", Type: "http", Input: map[string]any{"url": app.URL + "/in", "method": "POST",
		"headers": map[string]any{"Authorization": "Bearer {{secrets.TOKEN}}"},
		"body":    map[string]any{"title": "{{trigger.body.title}}"}}}
	gate := workflows.Step{ID: "gate", Type: "filter",
		Input: map[string]any{"left": "{{trigger.body.action}}", "op": "eq", "right": "opened"}}
	input := func(name string, trig workflows.Trigger, secrets map[string]string, steps ...workflows.Step) apiv1.WorkflowInput {
		var in apiv1.WorkflowInput
		raw := mustJSON(map[string]any{"name": name, "enabled": true, "trigger": trig, "steps": steps, "secrets": secrets})
		mustUnmarshal(t, raw, &in)
		return in
	}

	// Writes need workflows:edit and a valid definition.
	hookTrigger := workflows.Trigger{Type: workflows.TriggerWebhook, HMACSecret: "SIG"}
	good := input("pr-to-chat", hookTrigger, map[string]string{"SIG": "whsec", "TOKEN": "tok-123"}, gate, post)
	if code, b := e.browser().do("POST", base, good, nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous create: %d %s", code, b)
	}
	for name, in := range map[string]apiv1.WorkflowInput{
		"unknown step":   input("a", workflows.Trigger{Type: "manual"}, nil, workflows.Step{ID: "x", Type: "teleport"}),
		"unknown secret": input("a", workflows.Trigger{Type: "manual"}, nil, post),
		"hmac secret":    input("a", hookTrigger, map[string]string{"TOKEN": "t"}, post),
		"no steps":       input("a", workflows.Trigger{Type: "manual"}, nil),
		"bad cron":       input("a", workflows.Trigger{Type: "cron", Schedule: "every day"}, map[string]string{"TOKEN": "t"}, post),
		"foreign project": input("a", workflows.Trigger{Type: "event", Events: []string{"build.*"}, ProjectID: "prj_00000000000000000000000000"},
			map[string]string{"TOKEN": "t"}, post),
		"empty secret": input("a", workflows.Trigger{Type: "manual"}, map[string]string{"TOKEN": ""}, post),
	} {
		if code, b := alice.do("POST", base, in, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, b)
		}
	}
	var wf apiv1.Workflow
	code, b := alice.do("POST", base, good, &wf)
	if code != http.StatusCreated || wf.Version != 1 || strings.Join(wf.SecretNames, ",") != "SIG,TOKEN" ||
		strings.Contains(string(b), "tok-123") || strings.Contains(string(b), "whsec") {
		t.Fatalf("create: %d %s", code, b)
	}
	if code, b := alice.do("POST", base, good, nil); code != http.StatusConflict {
		t.Fatalf("duplicate name: %d %s", code, b)
	}

	// Webhook: the signature is required, the secret never leaves.
	body := `{"action":"opened","title":"hello"}`
	hook := func(path, sig, payload string) (int, string) {
		req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(payload))
		if sig != "" {
			req.Header.Set("X-Ployd-Signature", sig)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	sign := func(payload string) string {
		m := hmac.New(sha256.New, []byte("whsec"))
		m.Write([]byte(payload))
		return "sha256=" + hex.EncodeToString(m.Sum(nil))
	}
	if code, _ := hook("/w/"+wf.Id, "", body); code != http.StatusUnauthorized {
		t.Fatalf("unsigned: %d", code)
	}
	if code, _ := hook("/api/v1/hooks/"+wf.Id, sign("other"), body); code != http.StatusUnauthorized {
		t.Fatalf("wrong signature: %d", code)
	}
	if code, _ := hook("/w/wf_00000000000000000000000000", "", body); code != http.StatusNotFound {
		t.Fatalf("unknown workflow: %d", code)
	}
	waitRun := func(id string) apiv1.WorkflowRun {
		t.Helper()
		var run apiv1.WorkflowRun
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if code, b := alice.do("GET", "/workflow-runs/"+id, nil, &run); code != http.StatusOK {
				t.Fatalf("get run: %d %s", code, b)
			}
			if run.Status != "running" {
				return run
			}
		}
		t.Fatalf("run %s never finished: %+v", id, run)
		return run
	}
	runID := func(out string) string {
		var r struct{ RunID string }
		mustUnmarshal(t, []byte(out), &r)
		return r.RunID
	}
	code2, out := hook("/w/"+wf.Id, sign(body), body)
	if code2 != http.StatusAccepted {
		t.Fatalf("signed: %d %s", code2, out)
	}
	run := waitRun(runID(out))
	hookRunID := run.Id
	if run.Status != "succeeded" || run.TriggerKind != "webhook" || run.Attempts == nil || len(*run.Attempts) != 2 ||
		run.Output == nil || (*run.Output)["status"] != float64(200) {
		t.Fatalf("webhook run: %+v", run)
	}
	mu.Lock()
	got := [2]string{lastAuth, lastBody}
	mu.Unlock()
	if got[0] != "Bearer tok-123" || got[1] != `{"title":"hello"}` {
		t.Fatalf("the app received %q %q", got[0], got[1])
	}
	var raw []byte
	_, raw = alice.do("GET", "/workflow-runs/"+run.Id, nil, nil)
	if strings.Contains(string(raw), "tok-123") || !strings.Contains(string(raw), "Bearer •••") {
		t.Fatalf("history is not redacted: %s", raw)
	}

	// A filter that says no ends the run without calling the app.
	closed := `{"action":"closed","title":"bye"}`
	_, out = hook("/w/"+wf.Id, sign(closed), closed)
	if run := waitRun(runID(out)); run.Status != "filtered" || len(*run.Attempts) != 1 || count("/in") != 1 {
		t.Fatalf("filtered run: %+v (app hits %d)", run, count("/in"))
	}

	// A failing step: 1 try + 3 retries, every attempt in the history, then
	// the run fails. The app echoes the secret in its error page; it is redacted in the stored output.
	fail := input("always-500", workflows.Trigger{Type: "manual"}, map[string]string{"TOKEN": "tok-123"},
		workflows.Step{ID: "post", Type: "http", Input: map[string]any{"url": app.URL + "/fail",
			"headers": map[string]any{"Authorization": "Bearer {{secrets.TOKEN}}"}}})
	var failWF apiv1.Workflow
	if code, b := alice.do("POST", base, fail, &failWF); code != http.StatusCreated {
		t.Fatalf("create failing: %d %s", code, b)
	}
	var started apiv1.WorkflowRun
	if code, b := alice.do("POST", "/workflows/"+failWF.Id+"/runs", map[string]any{"x": 1}, &started); code != http.StatusAccepted {
		t.Fatalf("manual run: %d %s", code, b)
	}
	run = waitRun(started.Id)
	if run.Status != "failed" || run.Error == nil || !strings.Contains(*run.Error, "500") || len(*run.Attempts) != 4 ||
		count("/fail") != 4 {
		t.Fatalf("failing run: %+v (app hits %d)", run, count("/fail"))
	}
	for i, a := range *run.Attempts {
		if a.Attempt != i+1 || a.Status != "failed" || a.Error == nil || strings.Contains(*a.Error, "tok-123") ||
			a.Output == nil || strings.Contains(string(mustJSON(a.Output)), "tok-123") || !strings.Contains(string(mustJSON(a.Output)), "boom Bearer •••") {
			t.Errorf("attempt %d: %+v", i+1, a)
		}
	}

	// Event trigger: matching events of the team start one run each.
	ev := input("on-deploy", workflows.Trigger{Type: workflows.TriggerEvent, Events: []string{"deploy.succeeded"}},
		map[string]string{"TOKEN": "tok-123"},
		workflows.Step{ID: "post", Type: "http", Input: map[string]any{"url": app.URL + "/in", "body": "{{trigger.body.type}}"}})
	var evWF apiv1.Workflow
	if code, b := alice.do("POST", base, ev, &evWF); code != http.StatusCreated {
		t.Fatalf("create event workflow: %d %s", code, b)
	}
	for _, typ := range []string{"build.failed", "deploy.succeeded"} {
		if _, err := e.store.Events.Insert(e.ctx, db.Event{Type: typ, TeamID: team.Id, Actor: db.EventActor{Type: "system"},
			Data: map[string]any{"n": 1}}); err != nil {
			t.Fatal(err)
		}
	}
	var runs apiv1.WorkflowRunList
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if code, b := alice.do("GET", "/workflows/"+evWF.Id+"/runs", nil, &runs); code != http.StatusOK {
			t.Fatalf("list runs: %d %s", code, b)
		}
		if len(runs.Items) > 0 && runs.Items[0].Status != "running" {
			break
		}
	}
	if len(runs.Items) != 1 || runs.Items[0].Status != "succeeded" || runs.Items[0].TriggerKind != "event" ||
		(*runs.Items[0].Input)["body"].(map[string]any)["type"] != "deploy.succeeded" {
		t.Fatalf("event runs: %+v (error %v)", runs, func() any {
			if len(runs.Items) > 0 {
				return runs.Items[0].Error
			}
			return nil
		}())
	}

	// Edits: a changed definition is a new version; deleting removes it all.
	changed := input("pr-to-chat", hookTrigger, map[string]string{"SIG": "", "TOKEN": ""}, gate, post,
		workflows.Step{ID: "wait", Type: "delay", Input: map[string]any{"seconds": 0}})
	var upd apiv1.Workflow
	if code, b := alice.do("PUT", "/workflows/"+wf.Id, changed, &upd); code != http.StatusOK || upd.Version != 2 ||
		len(upd.Steps) != 3 || len(upd.SecretNames) != 2 {
		t.Fatalf("update: %d %s", code, b)
	}
	if code, b := alice.do("PUT", "/workflows/"+wf.Id, changed, &upd); code != http.StatusOK || upd.Version != 2 {
		t.Fatalf("same update: %d %s", code, b)
	}
	if code, _ := alice.do("DELETE", "/workflows/"+wf.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := alice.do("GET", "/workflow-runs/"+hookRunID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("run of a deleted workflow: %d", code)
	}
	var list struct{ Items []apiv1.Workflow }
	if code, b := alice.do("GET", base, nil, &list); code != http.StatusOK || len(list.Items) != 2 {
		t.Fatalf("list: %d %s", code, b)
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func mustUnmarshal(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
}
