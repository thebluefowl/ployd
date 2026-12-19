// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/runtimelogs"
)

// fakeLogs records the scope and parameters it was asked for.
type fakeLogs struct {
	scope  runtimelogs.Scope
	params runtimelogs.Params
	since  time.Time
	filter string
}

var at = time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)

func (f *fakeLogs) Query(_ context.Context, s runtimelogs.Scope, p runtimelogs.Params) ([]runtimelogs.Line, bool, error) {
	f.scope, f.params = s, p
	return []runtimelogs.Line{{At: at, Pod: "web-1", Stream: "stderr", Text: "boom"}}, true, nil
}

func (f *fakeLogs) Tail(_ context.Context, s runtimelogs.Scope, since time.Time, contains string,
	emit func(runtimelogs.Line) error) error {
	f.scope, f.since, f.filter = s, since, contains
	return emit(runtimelogs.Line{At: at, Pod: "web-1", Text: "hello"})
}

// The scope comes from the environment in the path, whatever the query
// says; only members who may view it read it; the stream resumes after
// Last-Event-ID.
func TestEnvironmentLogs(t *testing.T) {
	logs := &fakeLogs{}
	e := newEnvWith(t, func(c *apiserver.Config) { c.Logs = logs })
	f := e.fixture()
	other := e.fixture()
	viewer := e.teamToken(f.team.ID, "viewer", []string{"view"})

	var list apiv1.RuntimeLogList
	code, b := viewer.do("GET", "/environments/"+f.env.ID+"/logs?limit=5&q=boo&team="+other.team.ID+
		"&ployd_team="+other.team.ID, nil, &list)
	if code != http.StatusOK || len(list.Items) != 1 || list.Items[0].Text != "boom" || list.NextCursor == nil ||
		*list.NextCursor != "1767323045000000006" {
		t.Fatalf("list: %d %s", code, b)
	}
	if want := (runtimelogs.Scope{Namespace: f.team.Namespace, Team: f.team.ID, Project: f.project.ID,
		Environment: f.env.ID}); logs.scope != want || logs.params.Limit != 5 || logs.params.Contains != "boo" {
		t.Fatalf("scope %+v params %+v", logs.scope, logs.params)
	}

	// Another team's token and a cursor-less outsider cannot see this environment.
	if code, b := e.teamToken(other.team.ID, "viewer", []string{"view"}).do("GET",
		"/environments/"+f.env.ID+"/logs", nil, nil); code != http.StatusNotFound {
		t.Fatalf("other team: %d %s", code, b)
	}
	if code, _ := e.browser().do("GET", "/environments/"+f.env.ID+"/logs", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", code)
	}
	if code, b := viewer.do("GET", "/environments/"+f.env.ID+"/logs?cursor=nope", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("bad cursor: %d %s", code, b)
	}

	req, _ := http.NewRequestWithContext(e.ctx, "GET", e.srv.URL+"/api/v1/environments/"+f.env.ID+"/logs/stream?q=hel", nil)
	req.Header.Set("Authorization", "Bearer "+"pld_viewer_"+f.team.ID)
	req.Header.Set("Last-Event-ID", "100")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var got []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() && len(got) < 3 {
		if l := sc.Text(); strings.HasPrefix(l, "id:") || strings.HasPrefix(l, "event:") || strings.HasPrefix(l, "data:") {
			got = append(got, l)
		}
	}
	if len(got) != 3 || got[0] != "id: 1767323045000000006" || got[1] != "event: log" ||
		!strings.Contains(got[2], `"text":"hello"`) {
		t.Fatalf("events %v", got)
	}
	// Last-Event-ID 100 is older than the 14 days of log retention: clamped to it.
	if d := time.Since(logs.since); d < 13*24*time.Hour || d > 15*24*time.Hour {
		t.Fatalf("since %v", logs.since)
	}
	if logs.filter != "hel" || logs.scope.Environment != f.env.ID {
		t.Fatalf("tail scope %+v filter %q", logs.scope, logs.filter)
	}
}
