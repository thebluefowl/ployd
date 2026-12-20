// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/egress"
)

func TestResolve(t *testing.T) {
	scope := map[string]any{
		"trigger": map[string]any{"body": map[string]any{"title": "Hi", "n": float64(3), "tags": []any{"a", "b"}}},
		"steps":   map[string]any{"s1": map[string]any{"output": map[string]any{"status": float64(200)}}},
		"secrets": map[string]any{"TOKEN": "t0k3n"},
	}
	got, err := Resolve(map[string]any{
		"whole":  "{{ trigger.body.n }}",
		"text":   "Bearer {{secrets.TOKEN}} for {{trigger.body.title}} #{{trigger.body.n}}",
		"nested": []any{"{{steps.s1.output.status}}", "{{trigger.body.tags.1}}", float64(7)},
		"obj":    "{{trigger.body.tags}}",
		"plain":  "no template",
	}, scope)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"whole":  float64(3),
		"text":   "Bearer t0k3n for Hi #3",
		"nested": []any{float64(200), "b", float64(7)},
		"obj":    []any{"a", "b"},
		"plain":  "no template",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}
	for _, bad := range []string{"{{trigger.body.nope}}", "x {{steps.s2.output.a}}", "{{trigger.body.tags.9}}", "{{trigger.body.title.x}}"} {
		if _, err := Resolve(bad, scope); err == nil {
			t.Errorf("%q resolved", bad)
		}
	}
}

func TestRedact(t *testing.T) {
	secrets := map[string]string{"A": "s3cret", "B": "hunter2", "C": ""}
	got := Redact(map[string]any{
		"h":    map[string]any{"Authorization": "Bearer s3cret"},
		"list": []any{"x hunter2 y s3cret", float64(1)},
		"ok":   "nothing here",
	}, secrets)
	want := map[string]any{
		"h":    map[string]any{"Authorization": "Bearer " + Redacted},
		"list": []any{"x " + Redacted + " y " + Redacted, float64(1)},
		"ok":   "nothing here",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v", got)
	}
	if RedactString("dial s3cret: refused", secrets) != "dial •••: refused" {
		t.Fatal("RedactString")
	}
}

func TestBackoffSchedule(t *testing.T) {
	// The three retries of a failing step wait 5 s, 10 s and 20 s.
	var got []time.Duration
	for attempt := 1; attempt <= 3; attempt++ {
		got = append(got, DefaultBackoff(attempt))
	}
	if !reflect.DeepEqual(got, []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second}) {
		t.Fatalf("got %v", got)
	}
	if DefaultBackoff(30) != 5*time.Minute {
		t.Fatal("not capped")
	}
	if (Step{}).MaxAttempts() != 4 || (Step{Retries: new(0)}).MaxAttempts() != 1 {
		t.Fatal("max attempts")
	}
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"a":1}`)
	mac := hmac.New(sha256.New, []byte("k"))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	for _, h := range []string{sig, "sha256=" + sig, " sha256=" + sig + " "} {
		if !VerifySignature("k", h, body) {
			t.Errorf("%q refused", h)
		}
	}
	for _, h := range []string{"", "sha256=", "zz", sig[:10], strings.ToUpper(sig) + "0"} {
		if VerifySignature("k", h, body) {
			t.Errorf("%q accepted", h)
		}
	}
	if VerifySignature("other", sig, body) || VerifySignature("k", sig, []byte("x")) {
		t.Fatal("wrong key or body accepted")
	}
}

func TestMatchEvent(t *testing.T) {
	if !matchEvent([]string{"build.*"}, "build.succeeded") || !matchEvent([]string{"deploy.failed", "x.y"}, "x.y") ||
		matchEvent([]string{"build.*"}, "builder.x") || matchEvent([]string{"deploy.failed"}, "deploy.succeeded") {
		t.Fatal("matchEvent")
	}
}

func TestValidate(t *testing.T) {
	reg := NewRegistry(http.DefaultClient)
	ok := Definition{Trigger: Trigger{Type: TriggerWebhook, HMACSecret: "KEY"}, Steps: []Step{
		{ID: "gate", Type: "filter", Input: map[string]any{"left": "{{trigger.body.a}}", "op": "eq", "right": "x"}},
		{ID: "post", Type: "http", Input: map[string]any{"url": "https://e.example", "body": "{{steps.gate.output.pass}} {{secrets.KEY}}"}},
	}}
	if err := ok.Validate(reg, []string{"KEY"}); err != nil {
		t.Fatal(err)
	}
	bad := func(name string, d Definition, secrets ...string) {
		t.Helper()
		if err := d.Validate(reg, secrets); err == nil {
			t.Errorf("%s: valid", name)
		}
	}
	step := func(id, typ string, in map[string]any) Definition {
		return Definition{Trigger: Trigger{Type: TriggerManual}, Steps: []Step{{ID: id, Type: typ, Input: in}}}
	}
	bad("hmac secret missing", ok)
	bad("no steps", Definition{Trigger: Trigger{Type: TriggerManual}})
	bad("unknown type", step("a", "nope", nil))
	bad("bad id", step("A-b", "filter", nil))
	bad("forward ref", step("a", "http", map[string]any{"url": "{{steps.a.output.x}}"}))
	bad("unknown secret", step("a", "http", map[string]any{"url": "{{secrets.X}}"}))
	bad("bad root", step("a", "http", map[string]any{"url": "{{env.HOME}}"}))
	bad("retries", Definition{Trigger: Trigger{Type: TriggerManual}, Steps: []Step{{ID: "a", Type: "delay", Retries: new(9)}}})
	bad("event trigger", Definition{Trigger: Trigger{Type: TriggerEvent}, Steps: ok.Steps}, "KEY")
	bad("cron trigger", Definition{Trigger: Trigger{Type: TriggerCron, Schedule: "* * *"}, Steps: ok.Steps}, "KEY")
	bad("trigger type", Definition{Trigger: Trigger{Type: "x"}, Steps: ok.Steps}, "KEY")
	good := Definition{Trigger: Trigger{Type: TriggerCron, Schedule: "*/5 * * * *"}, Steps: ok.Steps}
	if err := good.Validate(reg, []string{"KEY"}); err != nil {
		t.Fatal(err)
	}
}

func TestDefinitionColumns(t *testing.T) {
	d := Definition{Trigger: Trigger{Type: TriggerEvent, Events: []string{"build.*"}},
		Steps: []Step{{ID: "a", Type: "delay", Input: map[string]any{"seconds": float64(1)}, Retries: new(2)}}}
	back, err := FromColumns(d.Graph(), d.TriggerMap())
	if err != nil || !reflect.DeepEqual(back, d) {
		t.Fatalf("%v\n%#v", err, back)
	}
	snap, err := ParseSnapshot(d.Snapshot())
	if err != nil || !reflect.DeepEqual(snap, d) {
		t.Fatalf("%v\n%#v", err, snap)
	}
}

func TestFilterAndDelaySteps(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		left, op, right any
		pass            bool
	}{
		{"opened", "eq", "opened", true}, {"opened", "ne", "opened", false}, {float64(1), "eq", "1", true},
		{"hello world", "contains", "lo w", true}, {float64(5), "gt", "3", true}, {"2", "lt", float64(1), false},
		{"x", "exists", nil, true}, {"", "exists", nil, false},
	} {
		res, err := filterStep{}.Run(ctx, map[string]any{"left": c.left, "op": c.op, "right": c.right})
		if err != nil || res.Stop == c.pass || res.Output["pass"] != c.pass {
			t.Errorf("%v %s %v: %+v %v", c.left, c.op, c.right, res, err)
		}
	}
	if _, err := (filterStep{}).Run(ctx, map[string]any{"left": "a", "op": "gt", "right": "1"}); !IsPermanent(err) {
		t.Errorf("gt on text: %v", err)
	}
	if _, err := (filterStep{}).Run(ctx, map[string]any{"op": "like"}); !IsPermanent(err) {
		t.Errorf("unknown op: %v", err)
	}
	res, err := delayStep(ctx, map[string]any{"seconds": float64(90000)})
	if err != nil || res.Delay != MaxDelay {
		t.Errorf("delay cap: %+v %v", res, err)
	}
	if _, err := delayStep(ctx, map[string]any{"seconds": "soon"}); !IsPermanent(err) {
		t.Errorf("delay input: %v", err)
	}
}

func TestHTTPStep(t *testing.T) {
	var gotBody, gotAuth, gotType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 100)
		n, _ := r.Body.Read(b)
		gotBody, gotAuth, gotType = string(b[:n]), r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"id":7}`))
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	allow := NewRegistry(egress.NewHTTPClient(egress.New(egress.Policy{AllowHosts: []string{"127.0.0.1"}}), egress.ClientOptions{}))
	step, _ := allow.Get("http")
	ctx := context.Background()

	res, err := step.Run(ctx, map[string]any{"url": srv.URL + "/ok", "headers": map[string]any{"Authorization": "Bearer x"},
		"body": map[string]any{"a": "b"}})
	if err != nil || res.Output["status"] != 200 || !reflect.DeepEqual(res.Output["body"], map[string]any{"id": float64(7)}) {
		t.Fatalf("%+v %v", res, err)
	}
	if gotBody != `{"a":"b"}` || gotAuth != "Bearer x" || gotType != "application/json" {
		t.Fatalf("request: %q %q %q", gotBody, gotAuth, gotType)
	}
	if _, err := step.Run(ctx, map[string]any{"url": srv.URL + "/missing"}); err == nil || !IsPermanent(err) {
		t.Fatalf("404 should not retry: %v", err)
	}
	if _, err := step.Run(ctx, map[string]any{"url": srv.URL + "/boom"}); err == nil || IsPermanent(err) {
		t.Fatalf("502 should retry: %v", err)
	}
	if _, err := step.Run(ctx, map[string]any{}); !IsPermanent(err) {
		t.Fatalf("no url: %v", err)
	}

	// The default policy refuses the same loopback server, and a refusal is
	// not retried.
	deny := NewRegistry(egress.NewHTTPClient(egress.New(egress.Policy{}), egress.ClientOptions{}))
	step, _ = deny.Get("http")
	_, err = step.Run(ctx, map[string]any{"url": "http://" + host + "/ok"})
	var denied *egress.DeniedError
	if !errors.As(err, &denied) || denied.Reason != egress.ReasonLoopback || !IsPermanent(err) {
		t.Fatalf("loopback: %v", err)
	}
	_, err = step.Run(ctx, map[string]any{"url": "http://169.254.169.254/latest/meta-data"})
	if !errors.As(err, &denied) || denied.Reason != egress.ReasonMetadata {
		t.Fatalf("metadata: %v", err)
	}
}
