// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/thebluefowl/ployd/internal/db"
)

// JobsChannel is announced (migration 00090) on every change to jobs.
const JobsChannel = "ployd_jobs"

// DefaultHistoryDays is how long run history is kept (main.md Jobs).
const DefaultHistoryDays = 30

// importEvents are the events after which a project's production release
// may have changed, so its ployd.toml jobs are imported again.
var importEvents = map[string]bool{"build.succeeded": true, "deploy.succeeded": true,
	"release.rolled_back": true, "release.promoted": true}

// Config configures a Scheduler.
type Config struct {
	Store  *db.Store
	Runner *Runner
	// HistoryDays is how long job_runs are kept (default 30).
	HistoryDays int
	// HistoryDaysOf, when set and above zero, overrides HistoryDays at each
	// prune: the install's retention setting (WP-18 admin area).
	HistoryDaysOf func(context.Context) int
	// Poll is how often the periodic jobs are rebuilt even without a
	// NOTIFY (default 30 s).
	Poll time.Duration
	// Workers is how many runs one replica works at once (default 50).
	Workers int
	// ImportOnStart imports every project's ployd.toml jobs at start.
	ImportOnStart bool
	// Register adds more workers to the River client (the workflow engine,
	// WP-25 a): River elects one leader per schema, and only the leader's
	// client enqueues its periodic jobs, so everything shares one client.
	Register func(*river.Workers)
	Log      *slog.Logger
}

// Scheduler fires HTTP jobs on their schedules with River. Every ployd-api
// replica runs one and keeps the same periodic jobs (River enqueues only on
// its elected leader); the inserted River jobs are worked by any replica.
type Scheduler struct {
	cfg    Config
	client *river.Client[pgx.Tx]
	log    *slog.Logger

	mu         sync.Mutex
	registered map[string]string // job ID -> schedule signature
	synced     chan struct{}     // closed after the first Sync
	syncOnce   sync.Once
}

// HTTPJobArgs is the River job that runs one tick of an HTTP job.
type HTTPJobArgs struct {
	JobID string `json:"job_id"`
}

// Kind implements river.JobArgs.
func (HTTPJobArgs) Kind() string { return "ployd_http_job" }

// RetentionArgs is the River job that prunes run history.
type RetentionArgs struct{}

// Kind implements river.JobArgs.
func (RetentionArgs) Kind() string { return "ployd_job_runs_retention" }

type httpJobWorker struct {
	river.WorkerDefaults[HTTPJobArgs]
	s *Scheduler
}

func (w *httpJobWorker) Work(ctx context.Context, j *river.Job[HTTPJobArgs]) error {
	_, err := w.s.cfg.Runner.Run(ctx, j.Args.JobID, TriggerSchedule, SystemActor)
	if errors.Is(err, db.ErrNotFound) || errors.Is(err, ErrNotHTTP) {
		return nil // deleted or changed since the tick was enqueued
	}
	if err != nil {
		w.s.log.Error("http job run", "job", j.Args.JobID, "err", err)
	}
	return nil // never retried by River: the next tick is the retry
}

// Timeout: the runner applies the job's own timeout per attempt.
func (w *httpJobWorker) Timeout(*river.Job[HTTPJobArgs]) time.Duration { return -1 }

type retentionWorker struct {
	river.WorkerDefaults[RetentionArgs]
	s *Scheduler
}

func (w *retentionWorker) Work(ctx context.Context, _ *river.Job[RetentionArgs]) error {
	_, err := w.s.Prune(ctx)
	return err
}

// New returns a Scheduler; Migrate must have run (ployd-api does it at
// start).
func New(cfg Config) (*Scheduler, error) {
	if cfg.Store == nil || cfg.Runner == nil {
		return nil, errors.New("jobs: Store and Runner are required")
	}
	if cfg.HistoryDays <= 0 {
		cfg.HistoryDays = DefaultHistoryDays
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 30 * time.Second
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 50
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	s := &Scheduler{cfg: cfg, log: cfg.Log, registered: map[string]string{}, synced: make(chan struct{})}
	workers := river.NewWorkers()
	river.AddWorker(workers, &httpJobWorker{s: s})
	river.AddWorker(workers, &retentionWorker{s: s})
	if cfg.Register != nil {
		cfg.Register(workers)
	}
	client, err := river.NewClient(riverpgxv5.New(cfg.Store.Pool), &river.Config{
		Queues:            map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: cfg.Workers}},
		Workers:           workers,
		JobTimeout:        -1,
		MaxAttempts:       1,
		FetchPollInterval: 500 * time.Millisecond,
		Logger:            cfg.Log.With("component", "river"),
		PeriodicJobs: []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return RetentionArgs{}, nil },
			&river.PeriodicJobOpts{ID: "ployd-job-runs-retention", RunOnStart: true})},
	})
	if err != nil {
		return nil, err
	}
	s.client = client
	return s, nil
}

// Client is the River client (for Config.Register's users to enqueue with).
func (s *Scheduler) Client() *river.Client[pgx.Tx] { return s.client }

// Migrate creates or upgrades River's tables.
func Migrate(ctx context.Context, store *db.Store) error {
	m, err := rivermigrate.New(riverpgxv5.New(store.Pool), nil)
	if err != nil {
		return err
	}
	_, err = m.Migrate(ctx, rivermigrate.DirectionUp, nil)
	return err
}

// Run starts River, imports ployd.toml jobs when configured, keeps the
// periodic jobs in step with the jobs table, and stops River when ctx ends.
func (s *Scheduler) Run(ctx context.Context) error {
	if err := s.client.Start(ctx); err != nil {
		return fmt.Errorf("start river: %w", err)
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = s.client.Stop(stop)
	}()
	if s.cfg.ImportOnStart {
		if err := ImportAll(ctx, s.cfg.Store); err != nil {
			s.log.Warn("importing ployd.toml jobs", "err", err)
		}
	}
	// LISTEN before the first Sync, so a change made between the two is
	// not missed until the next poll. A database that cannot be listened
	// to does not hold the scheduler up for more than a few seconds.
	kick := make(chan string, 64)
	ready := make(chan struct{})
	go s.listen(ctx, kick, ready)
	select {
	case <-ready:
	case <-ctx.Done():
		return nil
	case <-time.After(5 * time.Second):
	}
	tick := time.NewTicker(s.cfg.Poll)
	defer tick.Stop()
	for {
		if err := s.Sync(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("syncing job schedules", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case projectID := <-kick:
			if projectID != "" {
				if _, err := ImportRepoJobs(ctx, s.cfg.Store, projectID); err != nil {
					s.log.Warn("importing ployd.toml jobs", "project", projectID, "err", err)
				}
			}
		}
	}
}

// Synced is closed once the first Sync has finished (tests).
func (s *Scheduler) Synced() <-chan struct{} { return s.synced }

// listen turns NOTIFYs into kicks: "" for a jobs change, a project ID for
// an event after which its jobs are imported. It reconnects until ctx ends.
func (s *Scheduler) listen(ctx context.Context, kick chan<- string, ready chan struct{}) {
	var once sync.Once
	for ctx.Err() == nil {
		err := s.listenOnce(ctx, kick, func() { once.Do(func() { close(ready) }) })
		if ctx.Err() != nil {
			return
		}
		s.log.Warn("jobs listener stopped; reconnecting", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Scheduler) listenOnce(ctx context.Context, kick chan<- string, listening func()) error {
	conn, err := s.cfg.Store.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	for _, ch := range []string{JobsChannel, db.EventsChannel} {
		if _, err := conn.Exec(ctx, "LISTEN "+ch); err != nil {
			return err
		}
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "UNLISTEN *") }()
	send := func(v string) {
		select {
		case kick <- v:
		default: // a sync is already due
		}
	}
	listening()
	send("") // after a reconnect, catch up on what was missed meanwhile
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n.Channel == JobsChannel {
			send("")
			continue
		}
		ev, err := s.cfg.Store.Events.Get(ctx, n.Payload)
		if err != nil || !importEvents[ev.Type] || ev.ProjectID == nil {
			continue
		}
		send(*ev.ProjectID)
	}
}

func signature(j db.Job) string {
	return fmt.Sprintf("%s|%s", deref(j.Schedule), j.TimeZone)
}

// Sync makes the River periodic jobs match the enabled, scheduled HTTP jobs.
func (s *Scheduler) Sync(ctx context.Context) error {
	defer s.syncOnce.Do(func() { close(s.synced) })
	all, err := s.cfg.Store.Jobs.ListEnabled(ctx)
	if err != nil {
		return err
	}
	want := map[string]db.Job{}
	for _, j := range all {
		if j.Type == "http" && j.Path != nil {
			want[j.ID] = j
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pj := s.client.PeriodicJobs()
	for id, sig := range s.registered {
		if j, ok := want[id]; !ok || signature(j) != sig {
			pj.RemoveByID(id)
			delete(s.registered, id)
		}
	}
	var errs []error
	for id, j := range want {
		if _, ok := s.registered[id]; ok {
			continue
		}
		sched, err := ParseSchedule(deref(j.Schedule), j.TimeZone)
		if err != nil {
			errs = append(errs, fmt.Errorf("job %s: %w", id, err))
			continue
		}
		jobID := id
		if _, err := pj.AddSafely(river.NewPeriodicJob(sched, func() (river.JobArgs, *river.InsertOpts) {
			return HTTPJobArgs{JobID: jobID}, &river.InsertOpts{MaxAttempts: 1}
		}, &river.PeriodicJobOpts{ID: id})); err != nil {
			errs = append(errs, fmt.Errorf("job %s: %w", id, err))
			continue
		}
		s.registered[id] = signature(j)
	}
	return errors.Join(errs...)
}

// Prune deletes runs older than HistoryDays and closes runs left running
// by a replica that died (older than their job's longest possible run).
func (s *Scheduler) Prune(ctx context.Context) (int64, error) {
	if _, err := s.cfg.Store.Pool.Exec(ctx, `UPDATE job_runs r SET status = 'failed', finished_at = now(),
		error = 'abandoned: the replica running it stopped'
		FROM jobs j WHERE j.id = r.job_id AND r.status = 'running' AND r.finished_at IS NULL
		AND r.started_at < now() - make_interval(secs => j.timeout_seconds * (j.retries + 1) + 600)`); err != nil {
		return 0, err
	}
	days := s.cfg.HistoryDays
	if s.cfg.HistoryDaysOf != nil {
		if d := s.cfg.HistoryDaysOf(ctx); d > 0 {
			days = d
		}
	}
	cut := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	return s.cfg.Store.JobRuns.DeleteStartedBefore(ctx, cut)
}
