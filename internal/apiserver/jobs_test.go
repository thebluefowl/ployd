// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
)

// TestJobs covers the Phase 1 job operations for HTTP jobs: create, list,
// get, update, run now (through a real jobs.Runner against an httptest
// app), run history, delete, and what ployd.toml jobs and command jobs may
// not do.
func TestJobs(t *testing.T) {
	var auth atomic.Value
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte("refreshed"))
	}))
	defer app.Close()
	var store *db.Store
	e := newEnvWith(t, func(c *apiserver.Config) {
		store = c.Store
		c.Jobs = &jobs.Runner{Store: c.Store, Target: func(ctx context.Context, j db.Job) (jobs.Target, error) {
			return jobs.Target{BaseURL: app.URL, ProjectID: j.ProjectID}, nil
		}}
	})
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	p := e.createProject(alice, defaultTeam(t, alice).Id, repo, inst)

	// A production node-server release whose route timeout is 45 s and
	// whose ployd.toml has one job.
	envs, err := store.Environments.ListByProject(e.ctx, p.Id)
	if err != nil || len(envs) == 0 {
		t.Fatalf("environments: %v %v", envs, err)
	}
	rel, err := store.Releases.Create(e.ctx, db.Release{EnvironmentID: envs[0].ID, Source: "deploy", Workload: "node-server",
		RouteTimeoutSeconds: new(int32(45)),
		ResolvedConfig: map[string]any{"server": map[string]any{"routeTimeoutSeconds": float64(45)},
			"jobs": []any{map[string]any{"name": "refresh", "schedule": "*/30 * * * *", "path": "/api/cron/refresh"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Environments.SetCurrentRelease(e.ctx, envs[0].ID, rel.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.ImportRepoJobs(e.ctx, store, p.Id); err != nil {
		t.Fatal(err)
	}

	base := "/projects/" + p.Id + "/jobs"
	var j apiv1.Job
	code, b := alice.do("POST", base, apiv1.JobCreate{Name: "nightly", Type: "http", Schedule: new("0 3 * * *"),
		TimeZone: new("Asia/Singapore"), Path: new("/api/cron/nightly")}, &j)
	if code != http.StatusCreated || j.TimeoutSeconds != 45 || *j.DefinedInRepo || j.NextRunAt == nil ||
		*j.Method != "GET" || !j.Enabled {
		t.Fatalf("create: %d %s", code, b)
	}
	if code, b := alice.do("POST", base, apiv1.JobCreate{Name: "nightly", Type: "http", Path: new("/x")}, nil); code != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", code, b)
	}
	for name, in := range map[string]apiv1.JobCreate{
		"no path":     {Name: "a", Type: "http"},
		"bad cron":    {Name: "a", Type: "http", Path: new("/x"), Schedule: new("every day")},
		"@every":      {Name: "a", Type: "http", Path: new("/x"), Schedule: new("@every 1s")},
		"bad zone":    {Name: "a", Type: "http", Path: new("/x"), Schedule: new("0 * * * *"), TimeZone: new("Nowhere")},
		"bad name":    {Name: "Nightly", Type: "http", Path: new("/x")},
		"relative":    {Name: "a", Type: "http", Path: new("x")},
		"retries > 5": {Name: "a", Type: "http", Path: new("/x"), Retries: new(9)},
	} {
		if code, b := alice.do("POST", base, in, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, b)
		}
	}
	if code, b := alice.do("POST", base, apiv1.JobCreate{Name: "migrate", Type: "command", Command: new("npm run x")},
		nil); code != http.StatusNotImplemented {
		t.Fatalf("command job: %d %s", code, b)
	}

	var list struct{ Items []apiv1.Job }
	if code, b := alice.do("GET", base, nil, &list); code != http.StatusOK || len(list.Items) != 2 {
		t.Fatalf("list: %d %s", code, b)
	}
	var repoJob apiv1.Job
	for _, it := range list.Items {
		if it.Name == "refresh" {
			repoJob = it
		}
	}
	if !*repoJob.DefinedInRepo || repoJob.TimeoutSeconds != 45 {
		t.Fatalf("repo job: %+v", repoJob)
	}
	// A ployd.toml job can be paused, not edited or deleted.
	if code, b := alice.do("PATCH", "/jobs/"+repoJob.Id, apiv1.JobUpdate{Schedule: new("* * * * *")}, nil); code != http.StatusConflict ||
		errCode(b) != "defined_in_repo" {
		t.Fatalf("edit repo job: %d %s", code, b)
	}
	if code, b := alice.do("DELETE", "/jobs/"+repoJob.Id, nil, nil); code != http.StatusConflict {
		t.Fatalf("delete repo job: %d %s", code, b)
	}
	var paused apiv1.Job
	if code, b := alice.do("PATCH", "/jobs/"+repoJob.Id, apiv1.JobUpdate{Enabled: new(false)}, &paused); code != http.StatusOK ||
		paused.Enabled || paused.NextRunAt != nil {
		t.Fatalf("pause repo job: %d %s", code, b)
	}

	var upd apiv1.Job
	if code, b := alice.do("PATCH", "/jobs/"+j.Id, apiv1.JobUpdate{Schedule: new("*/5 * * * *"), Retries: new(2)},
		&upd); code != http.StatusOK || *upd.Schedule != "*/5 * * * *" || upd.Retries != 2 {
		t.Fatalf("update: %d %s", code, b)
	}

	// Run now: 202 with the running run, then it finishes.
	var run apiv1.JobRun
	if code, b := alice.do("POST", "/jobs/"+j.Id+"/runs", nil, &run); code != http.StatusAccepted ||
		run.Trigger != "manual" || run.TriggeredBy == nil {
		t.Fatalf("run: %d %s", code, b)
	}
	deadline := time.Now().Add(10 * time.Second)
	for run.Status == "running" {
		if time.Now().After(deadline) {
			t.Fatal("run never finished")
		}
		time.Sleep(50 * time.Millisecond)
		if code, b := alice.do("GET", "/job-runs/"+run.Id, nil, &run); code != http.StatusOK {
			t.Fatalf("get run: %d %s", code, b)
		}
	}
	if run.Status != "succeeded" || *run.HttpStatus != 200 || *run.ResponseBytes != 9 || *run.ResponseExcerpt != "refreshed" ||
		run.DurationMs == nil || *run.Attempts != 1 {
		t.Fatalf("finished run: %+v", run)
	}
	if a, _ := auth.Load().(string); !strings.HasPrefix(a, "Bearer ") || len(a) != len("Bearer ")+64 {
		t.Fatalf("Authorization = %q", a)
	}
	var runs apiv1.JobRunList
	if code, b := alice.do("GET", "/jobs/"+j.Id+"/runs?limit=10", nil, &runs); code != http.StatusOK ||
		len(runs.Items) != 1 || runs.Items[0].Id != run.Id {
		t.Fatalf("runs: %d %s", code, b)
	}
	var got apiv1.Job
	if code, b := alice.do("GET", "/jobs/"+j.Id, nil, &got); code != http.StatusOK || got.LastRun == nil ||
		got.LastRun.Id != run.Id {
		t.Fatalf("get: %d %s", code, b)
	}

	if code, b := alice.do("DELETE", "/jobs/"+j.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
	if code, _ := alice.do("GET", "/jobs/"+j.Id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("deleted job: %d", code)
	}
	if code, _ := alice.do("GET", "/job-runs/"+run.Id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("deleted job's run: %d", code)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action LIKE 'job.%'`); n != 5 {
		t.Fatalf("job writes audited: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = 'job'`); n < 5 {
		t.Fatalf("job outbox rows: %d", n)
	}
	// Someone outside the team cannot see the jobs.
	bob := e.browser()
	if code, _ := bob.do("GET", base, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous list: %d", code)
	}
}
