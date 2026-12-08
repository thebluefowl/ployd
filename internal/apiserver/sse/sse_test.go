// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package sse_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver/sse"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/migrations"
)

type fixture struct {
	store        *db.Store
	teamA, teamB db.Team
	projA, projB db.Project
	srv          *httptest.Server
	builder      *httptest.Server
	logs         map[string]string // build id → body the fake builder sends
}

// The caller's grants come from the X-Test-Team header (view on that team),
// so the tests exercise the filtering, not the API's sign-in.
func caller(r *http.Request) ([]sse.Grant, error) {
	t := r.Header.Get("X-Test-Team")
	if t == "" {
		return nil, errors.New("not signed in")
	}
	g := sse.Grant{TeamID: t, Permissions: []authz.Permission{authz.View}}
	if p := r.Header.Get("X-Test-Project"); p != "" {
		g.ProjectIDs = []string{p}
	}
	return []sse.Grant{g}, nil
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := dbtest.NewDatabase(t)
	ctx := context.Background()
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	f := &fixture{store: store, logs: map[string]string{}}
	for i, tm := range []*db.Team{&f.teamA, &f.teamB} {
		if *tm, err = store.Teams.Create(ctx, db.Team{Slug: fmt.Sprintf("t%d", i), Name: "T"}); err != nil {
			t.Fatal(err)
		}
	}
	if f.projA, err = store.Projects.Create(ctx, db.NewProject(f.teamA.ID, "a", "A", "o", "a", 1, "main")); err != nil {
		t.Fatal(err)
	}
	if f.projB, err = store.Projects.Create(ctx, db.NewProject(f.teamB.ID, "b", "B", "o", "b", 1, "main")); err != nil {
		t.Fatal(err)
	}
	f.builder = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/builds/"), "/logs")
		body, ok := f.logs[id]
		if !ok || r.URL.Query().Get("follow") != "1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.builder.Close)
	h := sse.New(sse.Config{Store: store, Caller: caller, BuilderURL: f.builder.URL,
		Heartbeat: 50 * time.Millisecond, Poll: 200 * time.Millisecond})
	t.Cleanup(h.Close)
	mux := http.NewServeMux()
	mux.Handle("/", apiv1.HandlerFromMux(handlers{h: h}, http.NewServeMux()))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// handlers routes the two SSE operations through the generated wrapper,
// as ployd-api will.
type handlers struct {
	apiv1.ServerInterface // nil: only the two methods below are called
	h                     *sse.Handler
}

func (s handlers) StreamBuildLogs(w http.ResponseWriter, r *http.Request, b apiv1.BuildId, p apiv1.StreamBuildLogsParams) {
	s.h.StreamBuildLogs(w, r, b, p)
}

func (s handlers) StreamEvents(w http.ResponseWriter, r *http.Request, p apiv1.StreamEventsParams) {
	s.h.StreamEvents(w, r, p)
}

func (f *fixture) build(t *testing.T, proj db.Project, status string) db.Build {
	t.Helper()
	ctx := context.Background()
	b, err := f.store.Builds.Create(ctx, db.Build{ProjectID: proj.ID, CommitSHA: strings.Repeat("a", 40),
		Branch: "main", Trigger: "push", Status: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if status != "queued" {
		if err := f.store.Builds.Start(ctx, b.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := f.store.Builds.SetStatus(ctx, b.ID, status); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

type frame struct{ id, event, data string }

func get(t *testing.T, f *fixture, path, team, lastID string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+path, nil)
	if team != "" {
		req.Header.Set("X-Test-Team", team)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// frames parses the SSE stream (comments dropped, retry kept as event
// "retry") until it ends.
func frames(resp *http.Response) <-chan frame {
	ch := make(chan frame, 100)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		var cur frame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if cur != (frame{}) {
					ch <- cur
				}
				cur = frame{}
			case strings.HasPrefix(line, ":"):
			case strings.HasPrefix(line, "id: "):
				cur.id = line[4:]
			case strings.HasPrefix(line, "event: "):
				cur.event = line[7:]
			case strings.HasPrefix(line, "data: "):
				cur.data = line[6:]
			case strings.HasPrefix(line, "retry: "):
				cur.event = "retry"
			}
		}
	}()
	return ch
}

func all(t *testing.T, ch <-chan frame) []frame {
	t.Helper()
	var out []frame
	timeout := time.After(5 * time.Second)
	for {
		select {
		case fr, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, fr)
		case <-timeout:
			t.Fatalf("stream did not end; got %v", out)
		}
	}
}

func TestBuildLogsReplayResumeAndEnd(t *testing.T) {
	f := newFixture(t)
	b := f.build(t, f.projA, "succeeded")
	f.logs[b.ID] = "checkout\ninstall\n" +
		`{"seq":3,"at":"2026-12-08T10:00:00Z","stream":"stderr","step":"build","text":"warn"}` + "\nupload\n"

	resp := get(t, f, "/builds/"+b.ID+"/logs", f.teamA.ID, "")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	got := all(t, frames(resp))
	if len(got) != 5 {
		t.Fatalf("want 4 lines and end, got %v", got)
	}
	for i, fr := range got[:4] {
		var l apiv1.LogLine
		if fr.event != "log" || fr.id != fmt.Sprint(i+1) || json.Unmarshal([]byte(fr.data), &l) != nil || l.Seq != int64(i+1) {
			t.Fatalf("line %d: %+v", i, fr)
		}
		if i == 2 && (l.Stream != "stderr" || l.Text != "warn" || *l.Step != "build") {
			t.Fatalf("json line: %+v", l)
		}
	}
	if got[4].event != "end" || got[4].data != `{"status":"succeeded"}` {
		t.Fatalf("end: %+v", got[4])
	}

	// Resume after seq 2.
	got = all(t, frames(get(t, f, "/builds/"+b.ID+"/logs", f.teamA.ID, "2")))
	if len(got) != 3 || got[0].id != "3" || got[1].id != "4" || got[2].event != "end" {
		t.Fatalf("resume: %v", got)
	}
}

func TestBuildLogsRunningBuildAsksToRetry(t *testing.T) {
	f := newFixture(t)
	b := f.build(t, f.projA, "running")
	f.logs[b.ID] = "one\ntwo\n" // the builder's stream broke mid-build
	got := all(t, frames(get(t, f, "/builds/"+b.ID+"/logs", f.teamA.ID, "")))
	if len(got) != 3 || got[2].event != "retry" {
		t.Fatalf("want two lines and a retry hint, no end: %v", got)
	}
}

func TestBuildLogsWaitsForQueuedBuild(t *testing.T) {
	f := newFixture(t)
	b := f.build(t, f.projA, "queued")
	f.logs[b.ID] = "hello\n"
	ch := frames(get(t, f, "/builds/"+b.ID+"/logs", f.teamA.ID, ""))
	time.Sleep(300 * time.Millisecond)
	ctx := context.Background()
	if err := f.store.Builds.Start(ctx, b.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Builds.SetStatus(ctx, b.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	got := all(t, ch)
	if len(got) != 2 || got[0].data == "" || got[1].data != `{"status":"failed"}` {
		t.Fatalf("got %v", got)
	}
}

func TestBuildLogsAccess(t *testing.T) {
	f := newFixture(t)
	b := f.build(t, f.projA, "succeeded")
	f.logs[b.ID] = "secret\n"
	if r := get(t, f, "/builds/"+b.ID+"/logs", "", ""); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous: %d", r.StatusCode)
	}
	if r := get(t, f, "/builds/"+b.ID+"/logs", f.teamB.ID, ""); r.StatusCode != http.StatusNotFound {
		t.Errorf("other team: %d", r.StatusCode)
	}
	if r := get(t, f, "/builds/"+db.NewID(db.PrefixBuild)+"/logs", f.teamA.ID, ""); r.StatusCode != http.StatusNotFound {
		t.Errorf("missing build: %d", r.StatusCode)
	}
}

func (f *fixture) event(t *testing.T, team db.Team, proj db.Project, typ string) db.Event {
	t.Helper()
	data := map[string]any{"buildId": db.NewID(db.PrefixBuild), "commitSha": strings.Repeat("b", 40)}
	if typ == "build.succeeded" {
		data["durationMs"] = 1200
	} else {
		data["branch"] = "main"
	}
	e, err := f.store.Events.Insert(context.Background(), db.Event{Type: typ, TeamID: team.ID, ProjectID: &proj.ID,
		Actor: db.EventActor{Type: "system"}, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func next(t *testing.T, ch <-chan frame) frame {
	t.Helper()
	select {
	case fr, ok := <-ch:
		if !ok {
			t.Fatal("stream ended")
		}
		return fr
	case <-time.After(3 * time.Second):
		t.Fatal("no event within 3 s")
	}
	return frame{}
}

func TestEventsLiveFilteredAndResumed(t *testing.T) {
	f := newFixture(t)
	f.event(t, f.teamA, f.projA, "build.started") // before connecting: not replayed
	schema := compileEvents(t)

	resp := get(t, f, "/events/stream", f.teamA.ID, "")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	ch := frames(resp)
	f.event(t, f.teamB, f.projB, "build.started") // another team's: never shown
	e1 := f.event(t, f.teamA, f.projA, "build.started")
	start := time.Now()
	fr := next(t, ch)
	if fr.id != e1.ID || fr.event != "build.started" {
		t.Fatalf("got %+v, want %s", fr, e1.ID)
	}
	t.Logf("event arrived in %v", time.Since(start))
	validateEvent(t, schema, fr.data)
	e2 := f.event(t, f.teamA, f.projA, "build.succeeded")
	if fr := next(t, ch); fr.id != e2.ID {
		t.Fatalf("got %+v, want %s", fr, e2.ID)
	}

	// Resume after e1: e2 is replayed, team B's event is not.
	ch2 := frames(get(t, f, "/events/stream?type=build.", f.teamA.ID, e1.ID))
	if fr := next(t, ch2); fr.id != e2.ID || fr.event != "build.succeeded" {
		t.Fatalf("resume got %+v", fr)
	}
	// Type filter: only build.succeeded.
	ch3 := frames(get(t, f, "/events/stream?type=build.succeeded", f.teamA.ID, ""))
	time.Sleep(100 * time.Millisecond)
	f.event(t, f.teamA, f.projA, "build.started")
	e4 := f.event(t, f.teamA, f.projA, "build.succeeded")
	if fr := next(t, ch3); fr.id != e4.ID {
		t.Fatalf("type filter got %+v", fr)
	}
}

func TestEventsAccess(t *testing.T) {
	f := newFixture(t)
	if r := get(t, f, "/events/stream", "", ""); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous: %d", r.StatusCode)
	}
	if r := get(t, f, "/events/stream?team="+f.teamB.ID, f.teamA.ID, ""); r.StatusCode != http.StatusForbidden {
		t.Errorf("other team: %d", r.StatusCode)
	}
}

func compileEvents(t *testing.T) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	b, _ := contracts.FS.ReadFile(contracts.EventsSchema)
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddResource(contracts.EventsSchema, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(contracts.EventsSchema)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validateEvent(t *testing.T, s *jsonschema.Schema, data string) {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(v); err != nil {
		t.Fatalf("event does not validate: %v\n%s", err, data)
	}
}
