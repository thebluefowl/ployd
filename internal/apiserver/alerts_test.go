// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/alerting"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/egress"
	"github.com/thebluefowl/ployd/internal/metricsq"
)

// fakeMetrics records the scope and series it was asked for.
type fakeMetrics struct {
	scope  metricsq.Scope
	series metricsq.Series
	step   time.Duration
}

func (f *fakeMetrics) Query(_ context.Context, s metricsq.Scope, series metricsq.Series, _, _ time.Time,
	step time.Duration) (metricsq.Result, error) {
	f.scope, f.series, f.step = s, series, step
	return metricsq.Result{Points: []metricsq.Point{{At: at, Value: 0.25}}}, nil
}

// The metrics scope comes from the environment in the path; the series is
// one of the named ones; only members who may view it read it.
func TestEnvironmentMetrics(t *testing.T) {
	m := &fakeMetrics{}
	e := newEnvWith(t, func(c *apiserver.Config) { c.Metrics = m })
	f, other := e.fixture(), e.fixture()
	viewer := e.teamToken(f.team.ID, "viewer", []string{"view"})

	var out apiv1.EnvironmentMetrics
	code, b := viewer.do("GET", "/environments/"+f.env.ID+"/metrics?series=error_rate&step=60&environment="+other.env.ID, nil, &out)
	if code != http.StatusOK || out.Series != "error_rate" || out.Unit != "ratio" || out.Source != "prometheus" ||
		len(out.Points) != 1 || out.Points[0].Value != 0.25 {
		t.Fatalf("metrics: %d %s", code, b)
	}
	if want := (metricsq.Scope{Namespace: f.team.Namespace, Environment: f.env.ID}); m.scope != want ||
		m.series != metricsq.ErrorRate || m.step != time.Minute {
		t.Fatalf("scope %+v series %s step %v", m.scope, m.series, m.step)
	}
	for _, q := range []string{"series=up", "series=", "", "series=cpu&step=1", "series=cpu&start=2026-01-02T00:00:00Z&end=2026-01-01T00:00:00Z",
		"series=cpu&start=2025-01-01T00:00:00Z&end=2026-01-01T00:00:00Z"} {
		if code, b := viewer.do("GET", "/environments/"+f.env.ID+"/metrics?"+q, nil, nil); code != http.StatusBadRequest {
			t.Errorf("%q: %d %s", q, code, b)
		}
	}
	if code, b := e.teamToken(other.team.ID, "viewer", []string{"view"}).do("GET",
		"/environments/"+f.env.ID+"/metrics?series=cpu", nil, nil); code != http.StatusNotFound {
		t.Fatalf("other team: %d %s", code, b)
	}
}

func TestMetricsNotAvailableWithoutASource(t *testing.T) {
	e := newEnv(t)
	f := e.fixture()
	if code, b := e.teamToken(f.team.ID, "viewer", []string{"view"}).do("GET",
		"/environments/"+f.env.ID+"/metrics?series=cpu", nil, nil); code != http.StatusNotImplemented {
		t.Fatalf("no source: %d %s", code, b)
	}
}

// Rules are created by project:admin, read by view, validated, scoped to
// the environment's team's channels; every change asks the operator to write
// the rule file again.
func TestAlertRulesCRUD(t *testing.T) {
	e := newEnv(t)
	f, other := e.fixture(), e.fixture()
	admin := e.teamToken(f.team.ID, "admin", []string{"view", "project:admin"})
	viewer := e.teamToken(f.team.ID, "viewer", []string{"view"})
	base := "/environments/" + f.env.ID + "/alert-rules"

	var ch apiv1.NotificationChannel
	if code, b := admin.do("POST", "/teams/"+f.team.ID+"/notification-channels", map[string]any{"name": "hooks", "kind": "webhook",
		"target": "https://hooks.example.com/secret-path"}, &ch); code != http.StatusCreated ||
		ch.Target != "hooks.example.com" || strings.Contains(string(b), "secret-path") {
		t.Fatalf("channel: %d %s", code, b)
	}
	var foreign apiv1.NotificationChannel
	if code, b := e.teamToken(other.team.ID, "admin", []string{"view", "project:admin"}).do("POST",
		"/teams/"+other.team.ID+"/notification-channels", map[string]any{"name": "theirs", "kind": "slack",
			"target": "https://hooks.slack.com/services/x"}, &foreign); code != http.StatusCreated {
		t.Fatalf("other channel: %d %s", code, b)
	}

	var r apiv1.AlertRule
	code, b := admin.do("POST", base, map[string]any{"name": "5xx", "series": "error_rate", "threshold": 0.05,
		"channelIds": []string{ch.Id}}, &r)
	if code != http.StatusCreated || r.Op != "gt" || r.ForSeconds != 60 || r.Severity != "warning" || !r.Enabled ||
		r.State != "ok" || r.Threshold != 0.05 || r.EnvironmentId != f.env.ID {
		t.Fatalf("create: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = 'alert_rules'`); n != 1 {
		t.Fatalf("%d outbox rows", n)
	}
	for name, body := range map[string]map[string]any{
		"unknown series":  {"name": "x", "series": "up", "threshold": 1},
		"no name":         {"name": " ", "series": "cpu", "threshold": 1},
		"bad op":          {"name": "x", "series": "cpu", "threshold": 1, "op": "eq"},
		"bad severity":    {"name": "x", "series": "cpu", "threshold": 1, "severity": "fatal"},
		"long for":        {"name": "x", "series": "cpu", "threshold": 1, "forSeconds": 90000},
		"foreign channel": {"name": "x", "series": "cpu", "threshold": 1, "channelIds": []string{foreign.Id}},
		"no threshold":    {"name": "x", "series": "cpu"},
	} {
		if code, b := admin.do("POST", base, body, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, b)
		}
	}
	// A viewer reads but cannot write.
	var list struct{ Items []apiv1.AlertRule }
	if code, b := viewer.do("GET", base, nil, &list); code != http.StatusOK || len(list.Items) != 2 { // the fixture's and ours
		t.Fatalf("list: %d %s", code, b)
	}
	if code, b := viewer.do("POST", base, map[string]any{"name": "x", "series": "cpu", "threshold": 1}, nil); code != http.StatusForbidden {
		t.Fatalf("viewer create: %d %s", code, b)
	}
	if code, b := viewer.do("PATCH", "/alert-rules/"+r.Id, map[string]any{"enabled": false}, nil); code != http.StatusForbidden {
		t.Fatalf("viewer update: %d %s", code, b)
	}
	if code, b := viewer.do("DELETE", "/alert-rules/"+r.Id, nil, nil); code != http.StatusForbidden {
		t.Fatalf("viewer delete: %d %s", code, b)
	}
	if code, _ := e.teamToken(other.team.ID, "admin", []string{"view", "project:admin"}).do("GET", "/alert-rules/"+r.Id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("other team reads the rule: %d", code)
	}

	var upd apiv1.AlertRule
	if code, b := admin.do("PATCH", "/alert-rules/"+r.Id, map[string]any{"threshold": 0.1, "op": "lt", "enabled": false,
		"channelIds": []string{}}, &upd); code != http.StatusOK || upd.Threshold != 0.1 || upd.Op != "lt" || upd.Enabled ||
		len(upd.ChannelIds) != 0 {
		t.Fatalf("update: %d %s", code, b)
	}
	// Deleting a channel takes it out of the rules.
	if code, b := admin.do("PATCH", "/alert-rules/"+r.Id, map[string]any{"channelIds": []string{ch.Id}}, nil); code != http.StatusOK {
		t.Fatalf("update channels: %d %s", code, b)
	}
	if code, b := admin.do("DELETE", "/notification-channels/"+ch.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete channel: %d %s", code, b)
	}
	if code, b := admin.do("GET", "/alert-rules/"+r.Id, nil, &upd); code != http.StatusOK || len(upd.ChannelIds) != 0 {
		t.Fatalf("rule after channel delete: %d %s", code, b)
	}
	if code, b := admin.do("DELETE", "/alert-rules/"+r.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
	// The stored target is sealed.
	if n := e.count(`SELECT count(*) FROM notification_channels WHERE convert_from(target, 'UTF8') LIKE '%hooks.example.com%'`); n != 0 {
		t.Fatal("a channel target is stored in plain text")
	}
}

func TestEmailChannelsNeedAMailServer(t *testing.T) {
	e := newEnv(t)
	f := e.fixture()
	admin := e.teamToken(f.team.ID, "admin", []string{"view", "project:admin"})
	if code, b := admin.do("POST", "/teams/"+f.team.ID+"/notification-channels", map[string]any{"name": "mail", "kind": "email",
		"target": "ops@example.com"}, nil); code != http.StatusBadRequest {
		t.Fatalf("no mail server: %d %s", code, b)
	}
	e2 := newEnvWith(t, func(c *apiserver.Config) { c.EmailChannels = true })
	f2 := e2.fixture()
	admin2 := e2.teamToken(f2.team.ID, "admin", []string{"view", "project:admin"})
	if code, b := admin2.do("POST", "/teams/"+f2.team.ID+"/notification-channels", map[string]any{"name": "mail", "kind": "email",
		"target": "ops@example.com"}, nil); code != http.StatusCreated {
		t.Fatalf("with a mail server: %d %s", code, b)
	}
	if code, b := admin2.do("POST", "/teams/"+f2.team.ID+"/notification-channels", map[string]any{"name": "bad", "kind": "email",
		"target": "nobody"}, nil); code != http.StatusBadRequest {
		t.Fatalf("bad address: %d %s", code, b)
	}
}

// WP-20 b acceptance, API side: what Prometheus posts for a rule moves it
// to firing once (alert.fired, a webhook delivery through the egress guard)
// and back to ok once (alert.resolved); repeats and unknown rules do
// nothing.
func TestPrometheusAlertsFireAndResolveRules(t *testing.T) {
	var mu sync.Mutex
	var hooks []map[string]any
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		hooks = append(hooks, m)
		mu.Unlock()
	}))
	defer hook.Close()
	var recv *alerting.Receiver
	e := newEnvWith(t, func(c *apiserver.Config) {
		recv = &alerting.Receiver{Store: c.Store, Token: alertToken, Log: c.Logger, Notify: &alerting.Notifier{HTTP: egress.NewHTTPClient(
			egress.New(egress.Policy{AllowHosts: []string{"127.0.0.1"}}), egress.ClientOptions{MaxRedirects: -1})}}
		c.Alerts = recv
	})
	f := e.fixture()
	ch, err := e.store.Alerts.CreateChannel(e.ctx, newChannel(f.team.ID, hook.URL))
	if err != nil {
		t.Fatal(err)
	}
	admin := e.teamToken(f.team.ID, "admin", []string{"view", "project:admin"})
	var r apiv1.AlertRule
	if code, b := admin.do("POST", "/environments/"+f.env.ID+"/alert-rules", map[string]any{"name": "5xx", "series": "error_rate",
		"threshold": 0.05, "severity": "critical", "channelIds": []string{ch.ID}}, &r); code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, b)
	}
	post := func(alerts ...map[string]any) int {
		b, _ := json.Marshal(alerts)
		req, _ := http.NewRequest(http.MethodPost, e.srv.URL+alerting.ReceiverPath, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+alertToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		recv.Wait()
		return resp.StatusCode
	}
	firing := map[string]any{"labels": map[string]string{alerting.RuleLabel: r.Id, "severity": "critical"},
		"annotations": map[string]string{"value": "0.5"}, "startsAt": time.Now().Add(-time.Minute),
		"endsAt": time.Now().Add(4 * time.Minute)}
	resolved := map[string]any{"labels": map[string]string{alerting.RuleLabel: r.Id}, "startsAt": time.Now().Add(-time.Minute),
		"endsAt": time.Now().Add(-time.Second)}
	unknown := map[string]any{"labels": map[string]string{alerting.RuleLabel: "alr_00000000000000000000000000"},
		"endsAt": time.Now().Add(time.Minute)}
	other := map[string]any{"labels": map[string]string{"alertname": "Watchdog"}}

	if c := post(firing, unknown, other); c != http.StatusOK {
		t.Fatalf("post: %d", c)
	}
	post(firing) // Prometheus resends every minute
	events := func(typ string) int {
		return e.count(`SELECT count(*) FROM events WHERE type = $1 AND environment_id = $2`, typ, f.env.ID)
	}
	if events("alert.fired") != 1 || events("alert.resolved") != 0 {
		t.Fatalf("fired %d resolved %d", events("alert.fired"), events("alert.resolved"))
	}
	var got apiv1.AlertRule
	if code, _ := admin.do("GET", "/alert-rules/"+r.Id, nil, &got); code != http.StatusOK || got.State != "firing" || got.FiringSince == nil {
		t.Fatalf("state %+v", got)
	}
	post(resolved)
	post(resolved)
	if events("alert.fired") != 1 || events("alert.resolved") != 1 {
		t.Fatalf("fired %d resolved %d", events("alert.fired"), events("alert.resolved"))
	}
	var evs struct {
		Items []map[string]any `json:"items"`
	}
	admin.do("GET", "/events?project="+f.project.ID+"&type=alert.", nil, &evs)
	if len(evs.Items) != 2 {
		t.Fatalf("events: %v", evs.Items)
	}
	for _, v := range evs.Items {
		validateEvent(t, v)
		if d, _ := v["data"].(map[string]any); d["alertRuleId"] != r.Id || d["name"] != "5xx" {
			t.Fatalf("event %v", v)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hooks) != 2 || hooks[0]["status"] != "firing" || hooks[0]["severity"] != "critical" || hooks[0]["value"] != 0.5 ||
		hooks[1]["status"] != "resolved" || hooks[0]["environmentId"] != f.env.ID {
		t.Fatalf("webhook deliveries: %v", hooks)
	}
}

func newChannel(teamID, target string) db.NotificationChannel {
	return db.NotificationChannel{TeamID: teamID, Name: "hook", Kind: "webhook", Target: target}
}

const alertToken = "alert-token-for-tests"
