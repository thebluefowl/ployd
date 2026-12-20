// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package alerting

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/egress"
)

func mkRule(id, series, op string, threshold float64) db.RuleWithNamespace {
	env := "env_01jf3vm12b4c6d8e0f2g4h6j8k"
	return db.RuleWithNamespace{Namespace: "ployd-t-acme", AlertRule: db.AlertRule{ID: id, EnvironmentID: &env,
		Expression: series, Op: op, Threshold: &threshold, ForSeconds: 120, Severity: "critical"}}
}

func TestRulesFile(t *testing.T) {
	file, skipped, err := RulesFile([]db.RuleWithNamespace{
		mkRule("alr_a", "error_rate", "gt", 0.05),
		mkRule("alr_b", "up{}", "gt", 1), // not a named series: left out
		mkRule("alr_c", "memory", "lt", 1e9),
	})
	if err != nil || len(skipped) != 1 {
		t.Fatalf("err %v, skipped %v", err, skipped)
	}
	var f struct {
		Groups []struct {
			Rules []struct {
				Alert, Expr, For string
				Labels           map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(file, &f); err != nil {
		t.Fatal(err)
	}
	rs := f.Groups[0].Rules
	if len(rs) != 2 || rs[0].Labels[RuleLabel] != "alr_a" || rs[0].For != "120s" || rs[0].Labels["severity"] != "critical" {
		t.Fatalf("rules = %+v", rs)
	}
	if !strings.HasSuffix(rs[0].Expr, ") > 0.05") || !strings.Contains(rs[0].Expr, `environment="env_01jf3vm12b4c6d8e0f2g4h6j8k"`) ||
		!strings.HasSuffix(rs[1].Expr, ") < 1e+09") {
		t.Fatalf("exprs = %q, %q", rs[0].Expr, rs[1].Expr)
	}
}

func TestRulesFileWithNoRulesIsValid(t *testing.T) {
	file, _, err := RulesFile(nil)
	if err != nil || !strings.Contains(string(file), "rules: []") {
		t.Fatalf("%s %v", file, err)
	}
}

func TestValidateTarget(t *testing.T) {
	ok := []struct{ kind, target string }{
		{KindEmail, "ops@example.com, dev@example.com"}, {KindSlack, "https://hooks.slack.com/services/T/B/x"},
		{KindWebhook, "http://example.com/hook"}}
	for _, c := range ok {
		if err := ValidateTarget(c.kind, c.target, true); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
	bad := []struct{ kind, target string }{
		{KindEmail, "not an address"}, {KindEmail, "Ops <ops@example.com>"}, {KindWebhook, "ftp://example.com"},
		{KindWebhook, "https://user:pw@example.com/"}, {KindSlack, "/relative"}, {"sms", "x"}}
	for _, c := range bad {
		if err := ValidateTarget(c.kind, c.target, true); err == nil {
			t.Errorf("%v accepted", c)
		}
	}
	if ValidateTarget(KindEmail, "ops@example.com", false) == nil {
		t.Error("email accepted without a mail server")
	}
}

func TestDescribeHidesTheURLPath(t *testing.T) {
	if got := Describe(KindSlack, "https://hooks.slack.com/services/T/B/secret"); got != "hooks.slack.com" {
		t.Errorf("slack = %q", got)
	}
	if got := Describe(KindEmail, "a@b.c"); got != "a@b.c" {
		t.Errorf("email = %q", got)
	}
}

// Webhook and Slack URLs are what users typed: the default guard refuses a
// loopback target, and only an allowed host is reached.
func TestWebhookAndSlackGoThroughTheEgressGuard(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		got = append(got, m)
	}))
	defer srv.Close()
	client := func(p egress.Policy) *http.Client {
		return egress.NewHTTPClient(egress.New(p), egress.ClientOptions{MaxRedirects: -1, Timeout: 5 * time.Second})
	}
	m := Message{Status: "firing", AlertRuleID: "alr_a", Name: "5xx", Severity: "warning", Message: "error_rate is above 0.05",
		At: time.Now()}
	web := db.NotificationChannel{Kind: KindWebhook, Target: srv.URL}
	slack := db.NotificationChannel{Kind: KindSlack, Target: srv.URL}

	blocked := &Notifier{HTTP: client(egress.Policy{})}
	err := blocked.Send(context.Background(), web, m)
	var denied *egress.DeniedError
	if !errors.As(err, &denied) || len(got) != 0 {
		t.Fatalf("a loopback webhook was not refused: %v (%d calls)", err, len(got))
	}

	allowed := &Notifier{HTTP: client(egress.Policy{AllowHosts: []string{"127.0.0.1"}})}
	if err := allowed.Send(context.Background(), web, m); err != nil {
		t.Fatal(err)
	}
	if err := allowed.Send(context.Background(), slack, m); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0]["alertRuleId"] != "alr_a" || got[0]["status"] != "firing" ||
		!strings.Contains(got[1]["text"].(string), "FIRING") {
		t.Fatalf("deliveries = %v", got)
	}
}

func TestNon2xxIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	n := &Notifier{HTTP: srv.Client()}
	if err := n.Send(context.Background(), db.NotificationChannel{Kind: KindWebhook, Target: srv.URL}, Message{}); err == nil {
		t.Fatal("a 500 was accepted")
	}
}

func TestReceiverRequiresItsToken(t *testing.T) {
	call := func(token, header string) int {
		rc := &Receiver{Token: token, Log: slog.Default()}
		req := httptest.NewRequest(http.MethodPost, ReceiverPath, strings.NewReader("[]"))
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		rc.ServeHTTP(w, req)
		return w.Code
	}
	for name, c := range map[string]struct {
		token, header string
		want          int
	}{
		"no token configured": {"", "Bearer ", 401}, "no token configured, none sent": {"", "", 401},
		"no header": {"s3cret", "", 401}, "wrong token": {"s3cret", "Bearer nope", 401},
		"wrong scheme": {"s3cret", "s3cret", 401}, "right token": {"s3cret", "Bearer s3cret", 200},
	} {
		if got := call(c.token, c.header); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}
