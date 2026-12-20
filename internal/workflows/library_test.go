// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/egress"
)

func testRegistry() *Registry {
	return NewRegistry(egress.NewHTTPClient(egress.New(egress.Policy{AllowHosts: []string{"127.0.0.1"}}), egress.ClientOptions{}))
}

func testCtx(reg *Registry) context.Context {
	scope := map[string]any{
		"trigger": map[string]any{"body": map[string]any{"status": "failed", "n": float64(3),
			"items": []any{map[string]any{"name": "a", "price": float64(5)}, map[string]any{"name": "b", "price": float64(15)}}}},
		"steps":   map[string]any{},
		"secrets": map[string]any{"TOKEN": "t0k3n"},
	}
	return WithRunInfo(context.Background(), RunInfo{TeamID: "team_1", WorkflowID: "wf_1", RunID: "run_1", Scope: scope, Registry: reg})
}

func TestJSONataFilterAndTransform(t *testing.T) {
	reg := testRegistry()
	ctx := testCtx(reg)
	f, _ := reg.Get("filter")
	for cond, pass := range map[string]bool{`trigger.body.status = "failed"`: true, `trigger.body.n > 5`: false,
		`$count(trigger.body.items[price > 10]) = 1`: true, `trigger.body.nope`: false} {
		res, err := f.Run(ctx, map[string]any{"condition": cond})
		if err != nil || res.Stop == pass || res.Output["pass"] != pass {
			t.Errorf("%s: %+v %v", cond, res, err)
		}
	}
	tr, _ := reg.Get("transform")
	res, err := tr.Run(ctx, map[string]any{"expression": `trigger.body.items[price > 10].name`})
	if err != nil || res.Output["result"] != "b" {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = tr.Run(ctx, map[string]any{"expression": `{"total": $sum(trigger.body.items.price)}`})
	if err != nil || !reflect.DeepEqual(res.Output["result"], map[string]any{"total": float64(20)}) {
		t.Fatalf("%+v %v", res, err)
	}
	// Secrets are not part of what expressions read; lambdas are refused.
	if res, err := tr.Run(ctx, map[string]any{"expression": `secrets.TOKEN`}); err != nil || res.Output["result"] != nil {
		t.Fatalf("secrets visible: %+v %v", res, err)
	}
	for _, bad := range []string{`$f := function(){ $f() }; $f()`, `trigger.body.[`, ``} {
		if _, err := tr.Run(ctx, map[string]any{"expression": bad}); !IsPermanent(err) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestJavaScriptSandbox(t *testing.T) {
	ctx := context.Background()
	res, err := jsStep(ctx, map[string]any{"code": `return {sum: input.a + input.b, who: typeof fetch + typeof require + typeof std + typeof os + typeof process}`,
		"input": map[string]any{"a": float64(1), "b": float64(2)}})
	if err != nil || !reflect.DeepEqual(res.Output["result"], map[string]any{"sum": float64(3), "who": "undefinedundefinedundefinedundefinedundefined"}) {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := jsStep(ctx, map[string]any{"code": `fetch("http://127.0.0.1/")`}); err == nil || !IsPermanent(err) {
		t.Fatalf("fetch: %v", err)
	}
	if _, err := jsStep(ctx, map[string]any{"code": `throw new Error("nope")`}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("throw: %v", err)
	}
	// An endless loop and a memory hog are stopped; the first at the 2 s limit.
	start := time.Now()
	_, err = jsStep(ctx, map[string]any{"code": `while (true) {}`})
	if d := time.Since(start); err == nil || !IsPermanent(err) || d < 1900*time.Millisecond || d > 6*time.Second {
		t.Fatalf("loop: %v after %s", err, d)
	}
	if _, err = jsStep(ctx, map[string]any{"code": `var a = []; while (true) { a.push(new Array(1e6).fill(1)); }`}); err == nil {
		t.Fatal("memory hog ran to the end")
	}
}

// echo records its input as its output.
var echo = StepFunc(func(_ context.Context, in map[string]any) (Result, error) {
	return Result{Output: map[string]any{"got": in["v"]}}, nil
})

func TestBranchAndForEach(t *testing.T) {
	reg := testRegistry()
	reg.Register("echo", echo)
	var calls []any
	reg.Register("rec", StepFunc(func(_ context.Context, in map[string]any) (Result, error) {
		calls = append(calls, in["v"])
		if in["v"] == "boom" {
			return Result{}, errors.New("boom")
		}
		return Result{Output: map[string]any{"v": in["v"]}}, nil
	}))
	ctx := testCtx(reg)
	step := func(id, typ string, in map[string]any) map[string]any {
		return map[string]any{"id": id, "type": typ, "input": in}
	}
	br, _ := reg.Get("branch")
	res, err := br.Run(ctx, map[string]any{"condition": `trigger.body.n > 2`,
		"then": []any{step("a", "echo", map[string]any{"v": "{{trigger.body.status}}"}), step("b", "echo", map[string]any{"v": "{{steps.a.output.got}}!"})},
		"else": []any{step("c", "echo", map[string]any{"v": "no"})}})
	if err != nil || res.Output["matched"] != true ||
		!reflect.DeepEqual(res.Output["results"], map[string]any{"a": map[string]any{"got": "failed"}, "b": map[string]any{"got": "failed!"}}) {
		t.Fatalf("then: %+v %v", res, err)
	}
	res, err = br.Run(ctx, map[string]any{"condition": `trigger.body.n > 9`, "then": []any{step("a", "echo", nil)}})
	if err != nil || res.Output["matched"] != false || len(res.Output["results"].(map[string]any)) != 0 {
		t.Fatalf("no else: %+v %v", res, err)
	}
	// A filter in an arm stops the run.
	res, err = br.Run(ctx, map[string]any{"condition": `true`, "then": []any{step("f", "filter", map[string]any{"condition": "false"}), step("x", "rec", map[string]any{"v": 1})}})
	if err != nil || !res.Stop || len(calls) != 0 {
		t.Fatalf("filter in branch: %+v %v %v", res, err, calls)
	}

	fe, _ := reg.Get("for_each")
	res, err = fe.Run(ctx, map[string]any{"items": []any{"x", "y"},
		"steps": []any{step("r", "rec", map[string]any{"v": "{{item}}-{{index}}"})}})
	want := []any{map[string]any{"r": map[string]any{"v": "x-0"}}, map[string]any{"r": map[string]any{"v": "y-1"}}}
	if err != nil || res.Output["count"] != 2 || !reflect.DeepEqual(res.Output["results"], want) || !reflect.DeepEqual(calls, []any{"x-0", "y-1"}) {
		t.Fatalf("for_each: %+v %v %v", res, err, calls)
	}
	// Sequential: the first failing item stops the loop.
	calls = nil
	if _, err = fe.Run(ctx, map[string]any{"items": []any{"boom", "z"}, "steps": []any{step("r", "rec", map[string]any{"v": "{{item}}"})}}); err == nil || len(calls) != 1 {
		t.Fatalf("failing item: %v %v", err, calls)
	}
	big := make([]any, MaxForEach+1)
	if _, err = fe.Run(ctx, map[string]any{"items": big, "steps": []any{step("r", "echo", nil)}}); !IsPermanent(err) {
		t.Fatalf("too many items: %v", err)
	}
	if _, err = fe.Run(ctx, map[string]any{"items": "nope", "steps": []any{step("r", "echo", nil)}}); !IsPermanent(err) {
		t.Fatalf("not a list: %v", err)
	}
}

func TestValidateLibrary(t *testing.T) {
	reg := testRegistry()
	reg.Register("echo", echo)
	ok := func(steps ...Step) error {
		return Definition{Trigger: Trigger{Type: TriggerManual}, Steps: steps}.Validate(reg, []string{"HOOK"})
	}
	nest := func(id, typ string, in map[string]any) map[string]any {
		return map[string]any{"id": id, "type": typ, "input": in}
	}
	if err := ok(Step{ID: "loop", Type: "for_each", Input: map[string]any{"items": "{{trigger.body.l}}",
		"steps": []any{nest("p", "slack", map[string]any{"url": "{{secrets.HOOK}}", "text": "{{item.name}} #{{index}}"})}}}); err != nil {
		t.Fatalf("valid for_each: %v", err)
	}
	for name, s := range map[string]Step{
		"item outside a loop": {ID: "a", Type: "echo", Input: map[string]any{"v": "{{item}}"}},
		"bad expression":      {ID: "a", Type: "filter", Input: map[string]any{"condition": "a ="}},
		"lambda":              {ID: "a", Type: "transform", Input: map[string]any{"expression": "function(){1}()"}},
		"slack needs a url":   {ID: "a", Type: "slack", Input: map[string]any{"text": "x"}},
		"slack bad url":       {ID: "a", Type: "slack", Input: map[string]any{"url": "ftp://x", "text": "x"}},
		"email bad address":   {ID: "a", Type: "email", Input: map[string]any{"to": "nobody", "subject": "s", "body": "b"}},
		"http bad scheme":     {ID: "a", Type: "http", Input: map[string]any{"url": "file:///etc/passwd"}},
		"js without code":     {ID: "a", Type: "javascript", Input: map[string]any{}},
		"branch w/o then":     {ID: "a", Type: "branch", Input: map[string]any{"condition": "true"}},
		"nested delay":        {ID: "a", Type: "for_each", Input: map[string]any{"items": []any{}, "steps": []any{nest("d", "delay", map[string]any{"seconds": 1})}}},
		"nested unknown ref":  {ID: "a", Type: "branch", Input: map[string]any{"condition": "true", "then": []any{nest("e", "echo", map[string]any{"v": "{{steps.zzz.output.x}}"})}}},
		"nested dup id":       {ID: "a", Type: "branch", Input: map[string]any{"condition": "true", "then": []any{nest("a", "echo", nil)}}},
		"too many nested":     {ID: "a", Type: "branch", Input: map[string]any{"condition": "true", "then": make([]any, MaxNestedSteps+1)}},
	} {
		if err := ok(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSlackAndEmailSteps(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		if r.URL.Path == "/bad" {
			http.Error(w, "no", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	reg := testRegistry()
	slack, _ := reg.Get("slack")
	res, err := slack.Run(context.Background(), map[string]any{"url": srv.URL + "/ok", "text": "hi <there>"})
	var sent map[string]string
	_ = json.Unmarshal([]byte(got), &sent)
	if err != nil || res.Output["sent"] != true || sent["text"] != "hi <there>" {
		t.Fatalf("%+v %v %q", res, err, got)
	}
	if _, err := slack.Run(context.Background(), map[string]any{"url": srv.URL + "/bad", "text": "x"}); err == nil || IsPermanent(err) {
		t.Fatalf("5xx should retry: %v", err)
	}
	// The default guard refuses the loopback server and does not retry.
	deny := NewRegistry(egress.NewHTTPClient(egress.New(egress.Policy{}), egress.ClientOptions{}))
	slack, _ = deny.Get("slack")
	if _, err := slack.Run(context.Background(), map[string]any{"url": srv.URL, "text": "x"}); !IsPermanent(err) {
		t.Fatalf("loopback: %v", err)
	}
	email, _ := reg.Get("email")
	if _, err := email.Run(context.Background(), map[string]any{"to": "a@example.com", "subject": "s", "body": "b"}); !IsPermanent(err) {
		t.Fatalf("no mail server: %v", err)
	}
}

type fakePlatform struct{ got []RunInfo }

func (f *fakePlatform) Deploy(_ context.Context, ri RunInfo, id string) (map[string]any, error) {
	f.got = append(f.got, ri)
	return map[string]any{"buildId": "bld_" + id}, nil
}
func (f *fakePlatform) Rollback(context.Context, RunInfo, string, string) (map[string]any, error) {
	return nil, Permanent(errors.New("nope"))
}
func (f *fakePlatform) RunJob(context.Context, RunInfo, string) (map[string]any, error) {
	return map[string]any{}, nil
}

type fakeGitHub struct{ issue string }

func (f *fakeGitHub) CreateIssue(_ context.Context, ri RunInfo, repo, title, _ string, labels []string) (map[string]any, error) {
	f.issue = ri.TeamID + " " + repo + " " + title + " " + strings.Join(labels, ",")
	return map[string]any{"number": 7}, nil
}
func (f *fakeGitHub) Comment(context.Context, RunInfo, string, int, string) (map[string]any, error) {
	return map[string]any{}, nil
}
func (f *fakeGitHub) CommitStatus(context.Context, RunInfo, string, string, string, string, string, string) (map[string]any, error) {
	return map[string]any{}, nil
}

func TestPloydAndGitHubSteps(t *testing.T) {
	reg := testRegistry()
	p, g := &fakePlatform{}, &fakeGitHub{}
	reg.Configure(Integrations{Platform: p, GitHub: g})
	ctx := testCtx(reg)
	ployd, _ := reg.Get("ployd")
	res, err := ployd.Run(ctx, map[string]any{"action": "deploy", "projectId": "prj_1"})
	if err != nil || res.Output["buildId"] != "bld_prj_1" || p.got[0].TeamID != "team_1" || p.got[0].WorkflowID != "wf_1" {
		t.Fatalf("%+v %v %+v", res, err, p.got)
	}
	if _, err := ployd.Run(ctx, map[string]any{"action": "rollback", "environmentId": "env_1", "releaseId": "rel_1"}); !IsPermanent(err) {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := ployd.Run(ctx, map[string]any{"action": "deploy"}); !IsPermanent(err) {
		t.Fatalf("no project: %v", err)
	}
	gh, _ := reg.Get("github")
	res, err = gh.Run(ctx, map[string]any{"action": "create_issue", "repo": "acme/app", "title": "Down", "labels": []any{"ops", "p1"}})
	if err != nil || res.Output["number"] != 7 || g.issue != "team_1 acme/app Down ops,p1" {
		t.Fatalf("%+v %v %q", res, err, g.issue)
	}
	if _, err := gh.Run(ctx, map[string]any{"action": "commit_status", "repo": "acme/app", "sha": "abc", "state": "ok"}); !IsPermanent(err) {
		t.Fatalf("bad state: %v", err)
	}
}
