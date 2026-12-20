// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package workflows is the workflow engine (WP-25 a): Zapier-like
// automations of one trigger and an ordered list of steps.
//
// A workflow's Definition (definition.go) is stored on workflows.graph and
// workflows.trigger; each run keeps a snapshot of it. Step inputs may hold
// {{trigger.body.x}}, {{steps.<id>.output.x}} and {{secrets.NAME}}
// (template.go); workflow secrets are sealed in Postgres and replaced by
// "•••" in everything stored: run input, step inputs, outputs and errors.
//
// Execution uses River, in the client ployd-api's jobs.Scheduler already
// runs (River elects one leader per schema, and only the leader's own
// periodic jobs fire, so there is one client; Engine.Register adds the
// workers). There is one River job per step attempt (StepArgs: run, step
// index, attempt), not a job with an internal loop and not River's own
// retries: a worker runs the attempt, then in one transaction records its
// result and inserts the next job (the next step, or the same step again
// after Backoff). A crash therefore never loses or repeats a finished
// attempt, every attempt is a step_runs row, and a replica that dies midway
// only repeats the attempt it was running (steps must be safe to repeat).
// A step is retried Retries (default 3) times, with 5 s, 10 s, 20 s ...
// backoff (capped at 5 min), unless it fails with Permanent; when attempts
// run out the run is failed.
//
// Triggers: webhook (Engine.Webhook, served as POST /w/<id> and
// /api/v1/hooks/<id>, optional HMAC-SHA256 signature), event (Run follows
// the events table, deduplicated by event id), cron (River periodic jobs,
// deduplicated by schedule time) and manual (Engine.Start).
package workflows

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/thebluefowl/ployd/internal/db"
)

// Run statuses (workflow_runs.status).
const (
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusFiltered  = "filtered" // a step (filter) stopped the run
)

// Errors of Webhook.
var (
	ErrNotFound     = errors.New("workflow not found")
	ErrBadSignature = errors.New("invalid webhook signature")
	// ErrDuplicate means a run with the same dedupe key already exists.
	ErrDuplicate = errors.New("workflow run already exists")
)

// DefaultBackoff is the pause after failed attempt number attempt (from 1):
// 5 s, 10 s, 20 s, ... at most 5 min.
func DefaultBackoff(attempt int) time.Duration {
	return min(5*time.Second<<max(attempt-1, 0), 5*time.Minute)
}

// Config configures an Engine.
type Config struct {
	Store    *db.Store
	Registry *Registry
	// Backoff is the pause after a failed attempt (default DefaultBackoff).
	Backoff func(attempt int) time.Duration
	// StepTimeout bounds one attempt (default 30 s).
	StepTimeout time.Duration
	// Poll is how often cron schedules are re-read (default 30 s).
	Poll time.Duration
	Log  *slog.Logger
}

// Engine runs workflows.
type Engine struct {
	cfg    Config
	client *river.Client[pgx.Tx]
	// registered: workflow ID -> cron signature of its periodic job.
	registered map[string]string
}

// New returns an Engine; call Register before the River client is built
// and SetClient after.
func New(cfg Config) *Engine {
	if cfg.Backoff == nil {
		cfg.Backoff = DefaultBackoff
	}
	if cfg.StepTimeout <= 0 {
		cfg.StepTimeout = 30 * time.Second
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 30 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Engine{cfg: cfg, registered: map[string]string{}}
}

// StepArgs is the River job of one step attempt.
type StepArgs struct {
	RunID   string `json:"run_id"`
	Index   int    `json:"index"`
	Attempt int    `json:"attempt"`
}

// Kind implements river.JobArgs.
func (StepArgs) Kind() string { return "ployd_workflow_step" }

// CronArgs is the River job a cron workflow's periodic job inserts.
type CronArgs struct {
	WorkflowID string `json:"workflow_id"`
}

// Kind implements river.JobArgs.
func (CronArgs) Kind() string { return "ployd_workflow_cron" }

type stepWorker struct {
	river.WorkerDefaults[StepArgs]
	e *Engine
}

func (w *stepWorker) Work(ctx context.Context, j *river.Job[StepArgs]) error {
	return w.e.work(ctx, j.Args)
}

// Timeout: the engine applies StepTimeout to the step itself.
func (w *stepWorker) Timeout(*river.Job[StepArgs]) time.Duration { return -1 }

type cronWorker struct {
	river.WorkerDefaults[CronArgs]
	e *Engine
}

func (w *cronWorker) Work(ctx context.Context, j *river.Job[CronArgs]) error {
	wf, err := w.e.cfg.Store.Workflows.Get(ctx, j.Args.WorkflowID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil || !wf.Enabled || wf.Trigger["type"] != TriggerCron {
		return err
	}
	at := j.ScheduledAt.UTC().Truncate(time.Minute)
	_, err = w.e.Start(ctx, wf, TriggerCron, map[string]any{"body": map[string]any{"scheduledAt": at.Format(time.RFC3339)}},
		"cron:"+at.Format(time.RFC3339))
	if errors.Is(err, ErrDuplicate) {
		return nil
	}
	return err
}

// Register adds the engine's workers to a River client's workers.
func (e *Engine) Register(w *river.Workers) {
	river.AddWorker(w, &stepWorker{e: e})
	river.AddWorker(w, &cronWorker{e: e})
}

// Validate checks d against the engine's step types and the workflow's
// secret names.
func (e *Engine) Validate(d Definition, secrets []string) error {
	return d.Validate(e.cfg.Registry, secrets)
}

// SetClient gives the engine the River client built with Register.
func (e *Engine) SetClient(c *river.Client[pgx.Tx]) { e.client = c }

// Start begins a run of wf (the trigger kind says why) with trigger input
// (the "body" and more of the {{trigger.*}} templates). A non-empty dedupe
// makes the start idempotent: a second start with the same key is
// ErrDuplicate.
func (e *Engine) Start(ctx context.Context, wf db.Workflow, kind string, input map[string]any, dedupe string) (db.WorkflowRun, error) {
	def, err := FromColumns(wf.Graph, wf.Trigger)
	if err != nil || len(def.Steps) == 0 {
		return db.WorkflowRun{}, fmt.Errorf("workflow %s has no valid definition", wf.ID)
	}
	secrets, err := e.cfg.Store.Workflows.Secrets(ctx, wf.ID)
	if err != nil {
		return db.WorkflowRun{}, err
	}
	run := db.WorkflowRun{WorkflowID: wf.ID, Version: wf.Version, Definition: def.Snapshot(), TriggerKind: kind,
		Input: Redact(input, secrets).(map[string]any)}
	if dedupe != "" {
		run.DedupeKey = &dedupe
	}
	err = e.cfg.Store.WithPgxTx(ctx, func(tx pgx.Tx, r *db.Repos) error {
		var err error
		if run, err = r.Workflows.CreateRun(ctx, run); err != nil {
			return err
		}
		_, err = e.client.InsertTx(ctx, tx, StepArgs{RunID: run.ID, Index: 0, Attempt: 1}, stepOpts(time.Time{}))
		return err
	})
	if errors.Is(err, db.ErrConflict) {
		return db.WorkflowRun{}, ErrDuplicate
	}
	return run, err
}

// stepOpts: River retries only infrastructure errors (the database being
// down); a step's own failures are retried by the engine.
func stepOpts(at time.Time) *river.InsertOpts {
	return &river.InsertOpts{MaxAttempts: 5, ScheduledAt: at}
}

// work runs one step attempt.
func (e *Engine) work(ctx context.Context, a StepArgs) error {
	st := e.cfg.Store
	run, err := st.Workflows.GetRun(ctx, a.RunID)
	if errors.Is(err, db.ErrNotFound) {
		return nil // workflow deleted
	}
	if err != nil || run.Status != StatusRunning {
		return err
	}
	def, err := ParseSnapshot(run.Definition)
	if err != nil || a.Index >= len(def.Steps) {
		return e.fail(ctx, run, "", 0, "run definition is unreadable", nil)
	}
	step := def.Steps[a.Index]
	secrets, err := st.Workflows.Secrets(ctx, run.WorkflowID)
	if err != nil {
		return err
	}
	scope, err := e.scope(ctx, run, secrets)
	if err != nil {
		return err
	}
	typ, known := e.cfg.Registry.Get(step.Type)
	var in any
	var rerr error
	if known {
		// Expressions and nested steps are left for the step to read.
		if in, rerr = Resolve(lazyOut(typ, step.Input), scope); rerr == nil {
			in = mergeLazy(typ, in.(map[string]any), step.Input)
		}
	}
	shown, _ := Redact(in, secrets).(map[string]any)
	sr, err := st.Workflows.BeginStepRun(ctx, db.StepRun{WorkflowRunID: run.ID, Step: step.ID, Attempt: a.Attempt, Input: shown})
	if err != nil {
		return err
	}
	var res Result
	switch {
	case !known:
		err = Permanent(fmt.Errorf("unknown step type %q", step.Type))
	case rerr != nil:
		err = Permanent(rerr)
	default:
		wf, werr := st.Workflows.Get(ctx, run.WorkflowID)
		if werr != nil {
			return werr
		}
		sctx, cancel := context.WithTimeout(ctx, e.cfg.StepTimeout)
		sctx = WithRunInfo(sctx, RunInfo{TeamID: wf.TeamID, WorkflowID: wf.ID, RunID: run.ID, Scope: scope, Registry: e.cfg.Registry})
		res, err = typ.Run(sctx, in.(map[string]any))
		cancel()
	}
	out, _ := Redact(res.Output, secrets).(map[string]any)
	ctx = context.WithoutCancel(ctx) // the result is recorded even when the replica is stopping
	if err != nil {
		msg := RedactString(err.Error(), secrets)
		if IsPermanent(err) || a.Attempt >= step.MaxAttempts() {
			return e.fail(ctx, run, step.ID, sr.ID, msg, out)
		}
		return st.WithPgxTx(ctx, func(tx pgx.Tx, r *db.Repos) error {
			if err := r.Workflows.FinishStepRun(ctx, sr.ID, "failed", out, msg); err != nil {
				return err
			}
			_, err := e.client.InsertTx(ctx, tx, StepArgs{RunID: run.ID, Index: a.Index, Attempt: a.Attempt + 1},
				stepOpts(time.Now().Add(e.cfg.Backoff(a.Attempt))))
			return err
		})
	}
	return st.WithPgxTx(ctx, func(tx pgx.Tx, r *db.Repos) error {
		if err := r.Workflows.FinishStepRun(ctx, sr.ID, "succeeded", out, ""); err != nil {
			return err
		}
		switch {
		case res.Stop:
			_, err := r.Workflows.FinishRun(ctx, run.ID, StatusFiltered, out, "")
			return err
		case a.Index == len(def.Steps)-1:
			_, err := r.Workflows.FinishRun(ctx, run.ID, StatusSucceeded, out, "")
			return err
		}
		var at time.Time
		if res.Delay > 0 {
			at = time.Now().Add(min(res.Delay, MaxDelay))
		}
		_, err := e.client.InsertTx(ctx, tx, StepArgs{RunID: run.ID, Index: a.Index + 1, Attempt: 1}, stepOpts(at))
		return err
	})
}

// fail records the failed attempt (when there is one) and fails the run.
func (e *Engine) fail(ctx context.Context, run db.WorkflowRun, step string, stepRunID int64, msg string, out map[string]any) error {
	if step != "" {
		msg = step + ": " + msg
	}
	return e.cfg.Store.WithTx(ctx, func(r *db.Repos) error {
		if stepRunID != 0 {
			if err := r.Workflows.FinishStepRun(ctx, stepRunID, "failed", out, msg); err != nil {
				return err
			}
		}
		_, err := r.Workflows.FinishRun(ctx, run.ID, StatusFailed, nil, msg)
		return err
	})
}

// scope is what templates read: the trigger input, the output of each
// step that succeeded, and the secrets.
func (e *Engine) scope(ctx context.Context, run db.WorkflowRun, secrets map[string]string) (map[string]any, error) {
	attempts, err := e.cfg.Store.Workflows.ListStepRuns(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	steps := map[string]any{}
	for _, a := range attempts {
		if a.Status == "succeeded" {
			steps[a.Step] = map[string]any{"output": emptyIfNil(a.Output)}
		}
	}
	sec := make(map[string]any, len(secrets))
	for k, v := range secrets {
		sec[k] = v
	}
	return map[string]any{"trigger": emptyIfNil(run.Input), "steps": steps, "secrets": sec}, nil
}

func emptyIfNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// Run keeps the engine's triggers going until ctx ends: cron schedules
// follow the workflows table (read every Poll and on SyncCron), and events
// are matched against event workflows.
func (e *Engine) Run(ctx context.Context) error {
	go e.dispatchEvents(ctx)
	t := time.NewTicker(e.cfg.Poll)
	defer t.Stop()
	for {
		if err := e.SyncCron(ctx); err != nil && ctx.Err() == nil {
			e.cfg.Log.Warn("syncing workflow schedules", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// SyncCron makes the River periodic jobs match the enabled cron workflows.
func (e *Engine) SyncCron(ctx context.Context) error {
	all, err := e.cfg.Store.Workflows.ListEnabled(ctx, TriggerCron, "")
	if err != nil {
		return err
	}
	sig := func(w db.Workflow) string { return fmt.Sprintf("%v|%v", w.Trigger["schedule"], w.Trigger["timeZone"]) }
	want := map[string]db.Workflow{}
	for _, w := range all {
		want[w.ID] = w
	}
	pj := e.client.PeriodicJobs()
	for id, s := range e.registered {
		if w, ok := want[id]; !ok || sig(w) != s {
			pj.RemoveByID(id)
			delete(e.registered, id)
		}
	}
	var errs []error
	for id, w := range want {
		if _, ok := e.registered[id]; ok {
			continue
		}
		spec, _ := w.Trigger["schedule"].(string)
		tz, _ := w.Trigger["timeZone"].(string)
		sched, err := parseSchedule(spec, tz)
		if err != nil {
			errs = append(errs, fmt.Errorf("workflow %s: %w", id, err))
			continue
		}
		wfID := id
		if _, err := pj.AddSafely(river.NewPeriodicJob(sched, func() (river.JobArgs, *river.InsertOpts) {
			return CronArgs{WorkflowID: wfID}, &river.InsertOpts{MaxAttempts: 5}
		}, &river.PeriodicJobOpts{ID: id})); err != nil {
			errs = append(errs, fmt.Errorf("workflow %s: %w", id, err))
			continue
		}
		e.registered[id] = sig(w)
	}
	return errors.Join(errs...)
}

// matchEvent reports whether typ is one of patterns (exact, or "build.*").
func matchEvent(patterns []string, typ string) bool {
	for _, p := range patterns {
		if p == typ || (strings.HasSuffix(p, ".*") && strings.HasPrefix(typ, p[:len(p)-1])) {
			return true
		}
	}
	return false
}
