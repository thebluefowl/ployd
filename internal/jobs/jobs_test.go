// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/migrations"
)

func ptr[T any](v T) *T { return &v }

// must panics on err, which fails the test with a stack trace.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

type fixture struct {
	store   *db.Store
	team    db.Team
	project db.Project
	env     db.Environment
	release db.Release
}

// newFixture is a migrated database (ours and River's) holding a team, a
// project and its production environment serving a node-server release
// whose resolved config is cfg.
func newFixture(t *testing.T, cfg map[string]any) *fixture {
	t.Helper()
	url := dbtest.NewDatabase(t)
	ctx := context.Background()
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	k := make([]byte, envelope.KeySize)
	_, _ = rand.Read(k)
	ks := must(envelope.NewStaticKeys("k1", map[string][]byte{"k1": k}))
	s := must(db.Open(ctx, url, envelope.NewLocal(ks)))
	t.Cleanup(s.Close)
	if err := jobs.Migrate(ctx, s); err != nil {
		t.Fatal(err)
	}
	f := &fixture{store: s}
	f.team = must(s.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"}))
	f.project = must(s.Projects.Create(ctx, db.Project{TeamID: f.team.ID, Slug: "web", Name: "web", RepoOwner: "acme",
		RepoName: "web", RepoInstallationID: 1, ProductionBranch: "main", RootDirectory: ".", PreviewMode: "none", RuntimeMemoryMiB: 512, BuildMemoryMiB: 4096}))
	f.env = must(s.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "production",
		Hostname: "web.ployd.test"}))
	f.deploy(t, cfg)
	return f
}

// deploy makes a new node-server release with cfg current in production.
func (f *fixture) deploy(t *testing.T, cfg map[string]any) {
	t.Helper()
	ctx := context.Background()
	rel := db.Release{EnvironmentID: f.env.ID, Source: "deploy",
		Workload: "node-server", ResolvedConfig: cfg, ImageRef: ptr("registry/web@sha256:" + strings.Repeat("a", 64))}
	// The route timeout is the release's column (as ployd-build writes it
	// from the plan's server.routeTimeoutSeconds).
	if sv, ok := cfg["server"].(map[string]any); ok {
		if v, ok := sv["routeTimeoutSeconds"].(float64); ok {
			rel.RouteTimeoutSeconds = ptr(int32(v))
		}
	}
	f.release = must(f.store.Releases.Create(ctx, rel))
	if err := f.store.Environments.SetCurrentRelease(ctx, f.env.ID, f.release.ID); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) job(t *testing.T, name, schedule, path string, timeout, retries int) db.Job {
	t.Helper()
	var sched *string
	if schedule != "" {
		sched = &schedule
	}
	return must(f.store.Jobs.Create(context.Background(), db.Job{ProjectID: f.project.ID, Name: name, Type: "http",
		Schedule: sched, Path: &path, TimeoutSeconds: timeout, Retries: retries, Enabled: true}))
}

func (f *fixture) runner(target string) *jobs.Runner {
	return &jobs.Runner{Store: f.store, RetryDelay: 10 * time.Millisecond,
		Target: func(ctx context.Context, j db.Job) (jobs.Target, error) {
			return jobs.Target{BaseURL: target, TeamID: f.team.ID, ProjectID: f.project.ID, EnvironmentID: f.env.ID,
				ReleaseID: f.release.ID}, nil
		}}
}

func (f *fixture) runs(t *testing.T, jobID string) []db.JobRun {
	t.Helper()
	runs, _, err := f.store.JobRuns.ListByJob(context.Background(), jobID, db.Page{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func (f *fixture) events(t *testing.T, typ string) []db.Event {
	t.Helper()
	all, err := f.store.Events.ListAfter(context.Background(), f.team.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []db.Event
	for _, e := range all {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

var (
	schemaOnce sync.Once
	schema     *jsonschema.Schema
)

// validEvent checks e against contracts/events.schema.json.
func validEvent(t *testing.T, e db.Event) {
	t.Helper()
	schemaOnce.Do(func() {
		c := jsonschema.NewCompiler()
		b, _ := contracts.FS.ReadFile("events.schema.json")
		doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		_ = c.AddResource("events.schema.json", doc)
		schema, err = c.Compile("events.schema.json")
		if err != nil {
			t.Fatal(err)
		}
	})
	m := map[string]any{"id": e.ID, "type": e.Type, "occurredAt": e.OccurredAt.UTC().Format(time.RFC3339Nano),
		"teamId": e.TeamID, "actor": e.Actor, "data": e.Data}
	if e.ProjectID != nil {
		m["projectId"] = *e.ProjectID
	}
	if e.EnvironmentID != nil {
		m["environmentId"] = *e.EnvironmentID
	}
	b, _ := json.Marshal(m)
	v, _ := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err := schema.Validate(v); err != nil {
		t.Fatalf("event does not validate: %v\n%s", err, b)
	}
}

func TestRunSendsCronSecretAndRecords(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	var gotAuth, gotMethod, gotPath atomic.Value
	body := strings.Repeat("x", 10000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		gotMethod.Store(r.Method)
		gotPath.Store(r.URL.Path)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	j := f.job(t, "refresh", "*/30 * * * *", "/api/cron/refresh", 5, 0)

	run, err := f.runner(srv.URL).Run(ctx, j.ID, jobs.TriggerManual, jobs.Actor{Type: "user", ID: "usr_x"})
	if err != nil {
		t.Fatal(err)
	}
	// No CRON_SECRET existed: one was generated as a runtime production var.
	vars := must(f.store.EnvVars.ListWithValues(ctx, f.project.ID))
	if len(vars) != 1 || vars[0].Key != "CRON_SECRET" || vars[0].Kind != "runtime" || vars[0].Scope != "production" ||
		len(vars[0].Value) != 64 {
		t.Fatalf("env vars = %+v", vars)
	}
	if a := gotAuth.Load(); a != "Bearer "+vars[0].Value {
		t.Errorf("Authorization = %v", a)
	}
	if gotMethod.Load() != "GET" || gotPath.Load() != "/api/cron/refresh" {
		t.Errorf("request = %v %v", gotMethod.Load(), gotPath.Load())
	}
	if run.Status != jobs.StatusSucceeded || deref(run.HTTPStatus) != 200 || deref(run.ResponseBytes) != 10000 ||
		len(deref(run.ResponseExcerpt)) != jobs.ExcerptBytes || run.DurationMs == nil || run.FinishedAt == nil ||
		run.Trigger != "manual" || deref(run.StartedBy) != "usr_x" || deref(run.ReleaseID) != f.release.ID ||
		run.Attempts != 1 {
		t.Fatalf("run = %+v", run)
	}
	stored := must(f.store.JobRuns.Get(ctx, run.ID))
	if stored.Status != jobs.StatusSucceeded || deref(stored.ResponseBytes) != 10000 {
		t.Errorf("stored = %+v", stored)
	}
	// The secret is reused, not regenerated, and an outbox row queued the
	// environment so the pods get it.
	if _, err := f.runner(srv.URL).Run(ctx, j.ID, jobs.TriggerSchedule, jobs.SystemActor); err != nil {
		t.Fatal(err)
	}
	if a := gotAuth.Load(); a != "Bearer "+vars[0].Value {
		t.Errorf("second Authorization = %v", a)
	}
	var queued int
	if err := f.store.Pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind = 'environment' AND object_id = $1`,
		f.env.ID).Scan(&queued); err != nil || queued != 1 {
		t.Errorf("outbox environment rows = %d, %v", queued, err)
	}
	evs := f.events(t, "job.run.finished")
	if len(evs) != 2 {
		t.Fatalf("job.run.finished events = %d", len(evs))
	}
	for _, e := range evs {
		validEvent(t, e)
	}
	if evs[0].Data["status"] != "succeeded" || evs[0].Data["runId"] != run.ID || evs[0].Data["httpStatus"] != float64(200) {
		t.Errorf("event data = %v", evs[0].Data)
	}
}

func TestExistingCronSecretIsUsed(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	must(f.store.EnvVars.Create(ctx, db.EnvVar{ProjectID: f.project.ID, Key: "CRON_SECRET", Kind: "runtime",
		Scope: "production", Value: "s3cret"}))
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	j := f.job(t, "a", "", "/x", 5, 0)
	if _, err := f.runner(srv.URL).Run(ctx, j.ID, jobs.TriggerManual, jobs.SystemActor); err != nil {
		t.Fatal(err)
	}
	if got.Load() != "Bearer s3cret" {
		t.Errorf("Authorization = %v", got.Load())
	}
	if n := len(must(f.store.EnvVars.ListByProject(ctx, f.project.ID))); n != 1 {
		t.Errorf("env vars = %d", n)
	}
}

func TestFailuresRetryAndAlert(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream down")
		}
	}))
	defer srv.Close()
	j := f.job(t, "a", "", "/x", 5, 2)
	r := f.runner(srv.URL)
	run := must(r.Run(ctx, j.ID, jobs.TriggerSchedule, jobs.SystemActor))
	if run.Status != jobs.StatusFailed || deref(run.HTTPStatus) != 502 || run.Attempts != 3 || calls.Load() != 3 ||
		deref(run.ResponseExcerpt) != "upstream down" || !strings.Contains(deref(run.Error), "502") {
		t.Fatalf("run = %+v (calls %d)", run, calls.Load())
	}
	_ = must(r.Run(ctx, j.ID, jobs.TriggerSchedule, jobs.SystemActor)) // still failing: no second alert
	fired := f.events(t, "alert.fired")
	if len(fired) != 1 || fired[0].Data["alertRuleId"] != "job-failed:"+j.ID {
		t.Fatalf("alert.fired = %+v", fired)
	}
	validEvent(t, fired[0])
	fail.Store(false)
	if run := must(r.Run(ctx, j.ID, jobs.TriggerSchedule, jobs.SystemActor)); run.Status != jobs.StatusSucceeded {
		t.Fatalf("run = %+v", run)
	}
	resolved := f.events(t, "alert.resolved")
	if len(resolved) != 1 {
		t.Fatalf("alert.resolved = %d", len(resolved))
	}
	validEvent(t, resolved[0])

	// A 4xx is not retried.
	calls.Store(0)
	notFound := httptest.NewServer(http.NotFoundHandler())
	defer notFound.Close()
	if run := must(f.runner(notFound.URL).Run(ctx, j.ID, jobs.TriggerSchedule, jobs.SystemActor)); run.Attempts != 1 ||
		run.Status != jobs.StatusFailed {
		t.Fatalf("404 run = %+v", run)
	}
}

func TestTimeout(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	j := f.job(t, "slow", "", "/slow", 1, 0)
	run := must(f.runner(srv.URL).Run(ctx, j.ID, jobs.TriggerManual, jobs.SystemActor))
	if run.Status != jobs.StatusTimedOut || *run.DurationMs < 900 || *run.DurationMs > 5000 {
		t.Fatalf("run = %+v", run)
	}
}

func TestNoProductionReleaseFails(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	other := must(f.store.Projects.Create(ctx, db.Project{TeamID: f.team.ID, Slug: "api", Name: "api",
		RepoOwner: "acme", RepoName: "api", RepoInstallationID: 1, ProductionBranch: "main", RootDirectory: ".", PreviewMode: "none", RuntimeMemoryMiB: 512, BuildMemoryMiB: 4096}))
	j := must(f.store.Jobs.Create(ctx, db.Job{ProjectID: other.ID, Name: "a", Type: "http", Path: ptr("/x"),
		Enabled: true}))
	r := &jobs.Runner{Store: f.store, Target: jobs.ServiceTargets(f.store, nil)}
	run := must(r.Run(ctx, j.ID, jobs.TriggerManual, jobs.SystemActor))
	if run.Status != jobs.StatusFailed || !strings.Contains(deref(run.Error), "no production release") {
		t.Fatalf("run = %+v", run)
	}
	// Command jobs are WP-19b.
	cj := must(f.store.Jobs.Create(ctx, db.Job{ProjectID: other.ID, Name: "b", Type: "command", Command: ptr("x"),
		Enabled: true}))
	if _, err := r.Run(ctx, cj.ID, jobs.TriggerManual, jobs.SystemActor); !errors.Is(err, jobs.ErrNotHTTP) {
		t.Fatalf("command job: %v", err)
	}
}

func TestServiceTargets(t *testing.T) {
	f := newFixture(t, map[string]any{})
	j := f.job(t, "a", "", "/x", 5, 0)
	tg, err := jobs.ServiceTargets(f.store, nil)(context.Background(), j)
	if err != nil {
		t.Fatal(err)
	}
	want := "http://" + strings.ReplaceAll(f.env.ID, "_", "-") + "." + f.team.Namespace + ".svc.cluster.local"
	if tg.BaseURL != want || tg.ReleaseID != f.release.ID || tg.EnvironmentID != f.env.ID {
		t.Fatalf("target = %+v, want %s", tg, want)
	}
}

func TestOverlapIsSkipped(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	defer srv.Close()
	j := f.job(t, "a", "", "/x", 30, 0)
	r := f.runner(srv.URL)
	first := must(r.Start(ctx, j.ID, jobs.TriggerManual, jobs.SystemActor))
	if first.Status != jobs.StatusRunning {
		t.Fatalf("first = %+v", first)
	}
	<-entered
	// A running job holds its lock on a connection of its own, never one
	// of the store's pool, which serves the API's requests.
	if n := f.store.Pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("%d pool connections held while a run is going", n)
	}
	second := must(r.Run(ctx, j.ID, jobs.TriggerSchedule, jobs.SystemActor))
	if second.Status != jobs.StatusSkippedOverlap || second.FinishedAt == nil {
		t.Fatalf("second = %+v", second)
	}
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := must(f.store.JobRuns.Get(ctx, first.ID))
		if got.Status == jobs.StatusSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first run never finished: %+v", got)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The lock was released: the next run goes ahead.
	if third := must(r.Run(ctx, j.ID, jobs.TriggerSchedule, jobs.SystemActor)); third.Status != jobs.StatusSucceeded {
		t.Fatalf("third = %+v", third)
	}
	for _, e := range f.events(t, "job.run.finished") {
		validEvent(t, e)
	}
}

// TestSchedulerRunsOnScheduleWithoutOverlap is the scheduler end to end on
// Postgres: River (leader) enqueues the job every second, the request
// takes 2.5 s, so ticks in between are recorded as skipped and the app
// never sees two at once.
func TestSchedulerRunsOnScheduleWithoutOverlap(t *testing.T) {
	f := newFixture(t, map[string]any{})
	var inFlight, maxInFlight, calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		calls.Add(1)
		time.Sleep(2500 * time.Millisecond)
	}))
	defer srv.Close()
	j := f.job(t, "tick", "@every 1s", "/tick", 10, 0)
	disabled := f.job(t, "off", "@every 1s", "/off", 10, 0)
	disabled.Enabled = false
	must(f.store.Jobs.Update(context.Background(), disabled))

	s, err := jobs.New(jobs.Config{Store: f.store, Runner: f.runner(srv.URL), Poll: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	deadline := time.Now().Add(45 * time.Second)
	for {
		var ok, skipped int
		for _, r := range f.runs(t, j.ID) {
			switch r.Status {
			case jobs.StatusSucceeded:
				ok++
			case jobs.StatusSkippedOverlap:
				skipped++
			}
		}
		if ok >= 2 && skipped >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 45 s: %d succeeded, %d skipped", ok, skipped)
		}
		time.Sleep(200 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if m := maxInFlight.Load(); m != 1 {
		t.Errorf("max requests in flight = %d, want 1", m)
	}
	if n := len(f.runs(t, disabled.ID)); n != 0 {
		t.Errorf("disabled job ran %d times", n)
	}
}

// TestSchedulerFollowsTableChanges: a job created while the scheduler runs
// is picked up through NOTIFY ployd_jobs, and one deleted stops.
func TestSchedulerFollowsTableChanges(t *testing.T) {
	f := newFixture(t, map[string]any{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	s := must(jobs.New(jobs.Config{Store: f.store, Runner: f.runner(srv.URL), Poll: time.Hour}))
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = s.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }() // River stops before the pool closes
	<-s.Synced()
	j := f.job(t, "late", "@every 1s", "/late", 5, 0)
	waitFor(t, 30*time.Second, func() bool { return calls.Load() >= 2 })
	if err := f.store.Jobs.Delete(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond) // a tick already enqueued may still run
	n := calls.Load()
	time.Sleep(3 * time.Second)
	if calls.Load() != n {
		t.Errorf("deleted job kept running: %d -> %d", n, calls.Load())
	}
}

func waitFor(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s", d)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestPruneKeepsHistoryDays(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	j := f.job(t, "a", "", "/x", 5, 0)
	old := must(f.store.JobRuns.Create(ctx, db.JobRun{JobID: j.ID, Trigger: "schedule", Status: "succeeded",
		StartedAt: time.Now().Add(-31 * 24 * time.Hour)}))
	recent := must(f.store.JobRuns.Create(ctx, db.JobRun{JobID: j.ID, Trigger: "schedule", Status: "succeeded",
		StartedAt: time.Now().Add(-29 * 24 * time.Hour)}))
	stuck := must(f.store.JobRuns.Create(ctx, db.JobRun{JobID: j.ID, Trigger: "schedule",
		StartedAt: time.Now().Add(-2 * time.Hour)}))
	going := must(f.store.JobRuns.Create(ctx, db.JobRun{JobID: j.ID, Trigger: "schedule"}))
	s := must(jobs.New(jobs.Config{Store: f.store, Runner: f.runner("http://unused")}))
	n, err := s.Prune(ctx)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if _, err := f.store.JobRuns.Get(ctx, old.ID); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("old run: %v", err)
	}
	if _, err := f.store.JobRuns.Get(ctx, recent.ID); err != nil {
		t.Errorf("recent run: %v", err)
	}
	if got := must(f.store.JobRuns.Get(ctx, stuck.ID)); got.Status != "failed" || got.Error == nil {
		t.Errorf("abandoned run = %+v", got)
	}
	if got := must(f.store.JobRuns.Get(ctx, going.ID)); got.Status != "running" {
		t.Errorf("running run = %+v", got)
	}
	// An install that keeps 7 days.
	s7 := must(jobs.New(jobs.Config{Store: f.store, Runner: f.runner("http://unused"), HistoryDays: 7}))
	if n, err := s7.Prune(ctx); err != nil || n != 1 {
		t.Errorf("7-day prune: %d, %v", n, err)
	}
}

func TestImportRepoJobs(t *testing.T) {
	cfg := map[string]any{"server": map[string]any{"routeTimeoutSeconds": float64(90)}, "jobs": []any{
		map[string]any{"name": "refresh", "schedule": "*/30 * * * *", "path": "/api/cron/refresh", "method": "GET",
			"retries": float64(1)},
		map[string]any{"name": "weekly", "schedule": "0 4 * * 5", "timezone": "Asia/Singapore", "path": "/api/cron/weekly",
			"timeout": "2m", "retries": float64(0)},
	}}
	f := newFixture(t, cfg)
	ctx := context.Background()
	dash := f.job(t, "manual", "", "/manual", 5, 0) // a dashboard job: left alone

	res := must(jobs.ImportRepoJobs(ctx, f.store, f.project.ID))
	if len(res.Upserted) != 2 || len(res.Deleted) != 0 || res.ReleaseID != f.release.ID {
		t.Fatalf("import = %+v", res)
	}
	refresh := must(f.store.Jobs.GetByName(ctx, f.project.ID, "refresh"))
	if !refresh.DefinedInRepo || refresh.Type != "http" || deref(refresh.Path) != "/api/cron/refresh" ||
		refresh.TimeoutSeconds != 90 || refresh.Retries != 1 || refresh.TimeZone != "UTC" || !refresh.Enabled {
		t.Errorf("refresh = %+v", refresh)
	}
	weekly := must(f.store.Jobs.GetByName(ctx, f.project.ID, "weekly"))
	if weekly.TimeoutSeconds != 120 || weekly.TimeZone != "Asia/Singapore" || weekly.Retries != 0 {
		t.Errorf("weekly = %+v", weekly)
	}
	// A project with HTTP jobs gets a CRON_SECRET at import.
	if vars := must(f.store.EnvVars.ListByProject(ctx, f.project.ID)); len(vars) != 1 || vars[0].Key != "CRON_SECRET" {
		t.Errorf("vars = %+v", vars)
	}
	var queued int
	_ = f.store.Pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind = 'job'`).Scan(&queued)
	if queued != 2 {
		t.Errorf("outbox job rows = %d", queued)
	}

	// Pausing a repo job survives a re-import; an unchanged import writes
	// nothing.
	refresh.Enabled = false
	must(f.store.Jobs.Update(ctx, refresh))
	if res := must(jobs.ImportRepoJobs(ctx, f.store, f.project.ID)); res.Changed() {
		t.Errorf("unchanged import = %+v", res)
	}
	if got := must(f.store.Jobs.GetByName(ctx, f.project.ID, "refresh")); got.Enabled {
		t.Errorf("re-import enabled a paused job")
	}

	// The next production release drops weekly and changes refresh.
	f.deploy(t, map[string]any{"jobs": []any{
		map[string]any{"name": "refresh", "schedule": "*/15 * * * *", "path": "/api/cron/refresh"},
	}})
	res = must(jobs.ImportRepoJobs(ctx, f.store, f.project.ID))
	if len(res.Upserted) != 1 || len(res.Deleted) != 1 || res.Deleted[0] != weekly.ID {
		t.Fatalf("second import = %+v", res)
	}
	if got := must(f.store.Jobs.GetByName(ctx, f.project.ID, "refresh")); deref(got.Schedule) != "*/15 * * * *" ||
		got.TimeoutSeconds != jobs.DefaultRouteTimeoutSeconds || got.ID != refresh.ID {
		t.Errorf("refresh after = %+v", got)
	}
	if _, err := f.store.Jobs.Get(ctx, dash.ID); err != nil {
		t.Errorf("dashboard job: %v", err)
	}
	// A release without jobs (or a rollback to one) removes the repo jobs.
	f.deploy(t, map[string]any{})
	res = must(jobs.ImportRepoJobs(ctx, f.store, f.project.ID))
	if len(res.Deleted) != 1 {
		t.Errorf("third import = %+v", res)
	}
	if all := must(f.store.Jobs.ListByProject(ctx, f.project.ID)); len(all) != 1 || all[0].ID != dash.ID {
		t.Errorf("jobs left = %+v", all)
	}
}

// TestSchedulerImportsOnDeploy: a build.succeeded event for the project
// makes the scheduler import the new release's jobs.
func TestSchedulerImportsOnDeploy(t *testing.T) {
	f := newFixture(t, map[string]any{})
	s := must(jobs.New(jobs.Config{Store: f.store, Runner: f.runner("http://unused"), Poll: time.Hour}))
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { _ = s.Run(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }() // River stops before the pool closes
	<-s.Synced()
	time.Sleep(300 * time.Millisecond) // the listener is up
	f.deploy(t, map[string]any{"jobs": []any{map[string]any{"name": "a", "schedule": "0 * * * *", "path": "/a"}}})
	must(f.store.Events.Insert(context.Background(), db.Event{Type: "build.succeeded", TeamID: f.team.ID,
		ProjectID: &f.project.ID, Actor: db.EventActor{Type: "system"}, Data: map[string]any{}}))
	waitFor(t, 15*time.Second, func() bool {
		_, err := f.store.Jobs.GetByName(context.Background(), f.project.ID, "a")
		return err == nil
	})
}

func TestValidateSchedule(t *testing.T) {
	for _, ok := range []string{"*/5 * * * *", "0 4 * * 5", "@daily", "0 0 1 jan mon"} {
		if err := jobs.ValidateSchedule(ok, "UTC"); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "* * * *", "0 * * * * *", "@every 1s", "61 * * * *", "CRON_TZ=UTC * * * * *"} {
		if err := jobs.ValidateSchedule(bad, "UTC"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := jobs.ValidateSchedule("0 * * * *", "Mars/Base"); err == nil {
		t.Error("bad zone accepted")
	}
	s := must(jobs.ParseSchedule("0 9 * * *", "Asia/Singapore"))
	next := s.Next(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	if !next.Equal(time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)) {
		t.Errorf("next = %s", next.UTC())
	}
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
