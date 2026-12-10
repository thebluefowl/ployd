// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/egress"
)

// ExcerptBytes is how much of a response body a run keeps.
const ExcerptBytes = 4096

// Run triggers (job_runs.trigger).
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
)

// Run statuses (contracts JobRunStatus).
const (
	StatusRunning        = "running"
	StatusSucceeded      = "succeeded"
	StatusFailed         = "failed"
	StatusTimedOut       = "timed_out"
	StatusSkippedOverlap = "skipped_overlap"
)

// ErrNotHTTP means the job is a command job (WP-19b).
var ErrNotHTTP = errors.New("only HTTP jobs run in Phase 1")

// Actor is who started a run (an event's actor).
type Actor struct {
	Type string // user, token, system, workflow
	ID   string
	Name string
}

// SystemActor starts scheduled runs.
var SystemActor = Actor{Type: "system", Name: "ployd-jobs"}

// Runner sends HTTP job runs and records them.
type Runner struct {
	Store  *db.Store
	Target TargetFunc
	// Policy is the outbound guard's base policy; each request also allows
	// exactly its target's host (the same-team Service exception).
	Policy egress.Policy
	Log    *slog.Logger
	// RetryDelay is the pause between attempts (default 1 s).
	RetryDelay time.Duration
	// Now is the clock (tests).
	Now func() time.Time
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// Run runs job jobID now and waits for it. When the previous run still
// holds the job's lock the run is recorded as skipped_overlap.
func (r *Runner) Run(ctx context.Context, jobID, trigger string, by Actor) (db.JobRun, error) {
	st, err := r.begin(ctx, jobID, trigger, by)
	if err != nil || st == nil || st.skipped != nil {
		return st.skippedOr(), err
	}
	return r.finish(ctx, st), nil
}

// Start begins a run and returns it while the request is still going (the
// API's "run now"): the returned run is running, or skipped_overlap.
func (r *Runner) Start(ctx context.Context, jobID, trigger string, by Actor) (db.JobRun, error) {
	st, err := r.begin(ctx, jobID, trigger, by)
	if err != nil || st == nil || st.skipped != nil {
		return st.skippedOr(), err
	}
	run := st.run
	go r.finish(context.WithoutCancel(ctx), st)
	return run, nil
}

type started struct {
	job     db.Job
	run     db.JobRun
	target  Target
	tErr    error
	conn    *pgx.Conn
	by      Actor
	skipped *db.JobRun
}

func (s *started) skippedOr() db.JobRun {
	if s == nil {
		return db.JobRun{}
	}
	if s.skipped != nil {
		return *s.skipped
	}
	return s.run
}

func lockKey(jobID string) string { return "ployd-job:" + jobID }

// begin takes the job's advisory lock on a connection of its own (held
// until finish) and inserts the running row; when the lock is taken it
// records a skipped_overlap run instead.
//
// The lock's connection is opened for the run, outside the store's pool:
// a run holds it for as long as the request takes (up to the route
// timeout), and borrowing it from the pool starved ployd-api (wave 6, CI:
// with pgxpool's default of four connections, the LISTEN connections and
// one 45 s run left none for requests, and the API stopped answering).
func (r *Runner) begin(ctx context.Context, jobID, trigger string, by Actor) (*started, error) {
	job, err := r.Store.Jobs.Get(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if job.Type != "http" || job.Path == nil {
		return nil, ErrNotHTTP
	}
	conn, err := pgx.ConnectConfig(ctx, r.Store.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, lockKey(jobID)).Scan(&locked); err != nil {
		_ = conn.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	target, tErr := r.Target(ctx, job)
	var rel *string
	if tErr == nil && target.ReleaseID != "" {
		rel = &target.ReleaseID
	}
	st := &started{job: job, target: target, tErr: tErr, by: by}
	var startedBy *string
	if by.ID != "" {
		startedBy = &by.ID
	}
	now := r.now()
	if !locked {
		_ = conn.Close(context.WithoutCancel(ctx))
		run, err := r.Store.JobRuns.Create(ctx, db.JobRun{JobID: jobID, ReleaseID: rel, Status: StatusRunning,
			Trigger: trigger, StartedBy: startedBy, StartedAt: now})
		if err != nil {
			return nil, err
		}
		zero := int64(0)
		run.Status, run.FinishedAt, run.DurationMs = StatusSkippedOverlap, &now, &zero
		msg := "the previous run was still going"
		run.Error = &msg
		if run, err = r.Store.JobRuns.Finish(ctx, run); err != nil {
			return nil, err
		}
		r.emit(ctx, st, run)
		st.skipped = &run
		return st, nil
	}
	st.conn = conn
	st.run, err = r.Store.JobRuns.Create(ctx, db.JobRun{JobID: jobID, ReleaseID: rel, Status: StatusRunning,
		Trigger: trigger, StartedBy: startedBy, StartedAt: now})
	if err != nil {
		r.unlock(st)
		return nil, err
	}
	return st, nil
}

func (r *Runner) unlock(st *started) {
	if st.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Closing the session releases the lock too; unlock first so a
	// slow close does not hold the next run off.
	_, _ = st.conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, lockKey(st.job.ID))
	_ = st.conn.Close(ctx)
	st.conn = nil
}

// finish sends the request (with retries), records the result, emits the
// events and releases the lock.
func (r *Runner) finish(ctx context.Context, st *started) db.JobRun {
	defer r.unlock(st)
	run := st.run
	out := r.send(ctx, st)
	end := r.now()
	dur := max(end.Sub(run.StartedAt).Milliseconds(), 0)
	run.Status, run.FinishedAt, run.DurationMs, run.Attempts = out.status, &end, &dur, out.attempts
	run.HTTPStatus, run.ResponseBytes = out.httpStatus, out.size
	if out.excerpt != nil {
		run.ResponseExcerpt = out.excerpt
	}
	if out.err != "" {
		e := out.err
		run.Error = &e
	}
	saved, err := r.Store.JobRuns.Finish(context.WithoutCancel(ctx), run)
	if err != nil {
		r.log().Error("recording job run", "job", st.job.ID, "run", run.ID, "err", err)
		return run
	}
	r.emit(ctx, st, saved)
	return saved
}

type outcome struct {
	status     string
	attempts   int
	httpStatus *int
	size       *int64
	excerpt    *string
	err        string
}

func (r *Runner) send(ctx context.Context, st *started) outcome {
	if st.tErr != nil {
		return outcome{status: StatusFailed, err: st.tErr.Error()}
	}
	secret, _, err := CronSecret(ctx, r.Store, st.job.ProjectID)
	if err != nil {
		return outcome{status: StatusFailed, err: "CRON_SECRET: " + err.Error()}
	}
	u, err := url.Parse(strings.TrimRight(st.target.BaseURL, "/") + *st.job.Path)
	if err != nil {
		return outcome{status: StatusFailed, err: err.Error()}
	}
	policy := r.Policy
	policy.AllowHosts = append(append([]string(nil), policy.AllowHosts...), u.Hostname())
	timeout := time.Duration(max(st.job.TimeoutSeconds, 1)) * time.Second
	client := egress.NewHTTPClient(egress.New(policy), egress.ClientOptions{MaxRedirects: -1, Timeout: timeout})
	delay := r.RetryDelay
	if delay == 0 {
		delay = time.Second
	}
	var out outcome
	for attempt := 1; attempt <= 1+st.job.Retries; attempt++ {
		out = r.attempt(ctx, client, st, u, secret, timeout)
		out.attempts = attempt
		// Retry only what a retry may fix: no answer, or a 5xx.
		if out.status == StatusSucceeded || (out.httpStatus != nil && *out.httpStatus < 500) || ctx.Err() != nil {
			break
		}
		if attempt <= st.job.Retries {
			select {
			case <-ctx.Done():
			case <-time.After(delay):
			}
		}
	}
	return out
}

func (r *Runner) attempt(ctx context.Context, client *http.Client, st *started, u *url.URL, secret string,
	timeout time.Duration) outcome {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, st.job.Method, u.String(), nil)
	if err != nil {
		return outcome{status: StatusFailed, err: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("User-Agent", "ployd-cron/1.0")
	req.Header.Set("X-Ployd-Job", st.job.Name)
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return outcome{status: StatusTimedOut, err: fmt.Sprintf("no response within %s", timeout)}
		}
		return outcome{status: StatusFailed, err: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	var head strings.Builder
	n, rerr := io.Copy(io.Discard, io.TeeReader(resp.Body, &capped{b: &head, left: ExcerptBytes}))
	code := resp.StatusCode
	ex := strings.ToValidUTF8(head.String(), "�")
	out := outcome{httpStatus: &code, size: &n, excerpt: &ex, status: StatusFailed}
	switch {
	case rerr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		out.status, out.err = StatusTimedOut, fmt.Sprintf("response not finished within %s", timeout)
	case rerr != nil:
		out.err = "reading the response: " + rerr.Error()
	case code >= 200 && code < 300:
		out.status = StatusSucceeded
	default:
		out.err = fmt.Sprintf("the app answered %d", code)
	}
	return out
}

// capped keeps the first left bytes written to it.
type capped struct {
	b    *strings.Builder
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	if c.left > 0 {
		k := min(len(p), c.left)
		c.b.Write(p[:k])
		c.left -= k
	}
	return len(p), nil
}

// emit writes job.run.finished and, when the job's health changed, an
// alert.fired or alert.resolved event. Failures are logged: the run is
// already recorded.
func (r *Runner) emit(ctx context.Context, st *started, run db.JobRun) {
	ctx = context.WithoutCancel(ctx)
	p, err := r.Store.Projects.Get(ctx, st.job.ProjectID)
	if err != nil {
		r.log().Error("job event: project", "job", st.job.ID, "err", err)
		return
	}
	data := map[string]any{"jobId": st.job.ID, "runId": run.ID, "status": run.Status, "durationMs": deref(run.DurationMs)}
	if run.HTTPStatus != nil {
		data["httpStatus"] = *run.HTTPStatus
	}
	if run.ReleaseID != nil {
		data["releaseId"] = *run.ReleaseID
	}
	actor := db.EventActor{Type: st.by.Type, ID: st.by.ID, Name: st.by.Name}
	var envID *string
	if st.target.EnvironmentID != "" {
		envID = &st.target.EnvironmentID
	}
	ev := []db.Event{{Type: "job.run.finished", TeamID: p.TeamID, ProjectID: &p.ID, EnvironmentID: envID,
		Actor: actor, Data: data}}
	if run.Status != StatusSkippedOverlap {
		prev, err := r.previousFinished(ctx, st.job.ID, run.ID)
		if err != nil {
			r.log().Warn("job event: previous run", "job", st.job.ID, "err", err)
		}
		failed := run.Status == StatusFailed || run.Status == StatusTimedOut
		wasFailing := prev == StatusFailed || prev == StatusTimedOut
		rule := "job-failed:" + st.job.ID
		name := "Job " + st.job.Name + " failed"
		sys := db.EventActor{Type: "system", Name: "ployd-jobs"}
		switch {
		case failed && !wasFailing:
			msg := run.Status
			if run.Error != nil {
				msg = *run.Error
			}
			ev = append(ev, db.Event{Type: "alert.fired", TeamID: p.TeamID, ProjectID: &p.ID, EnvironmentID: envID,
				Actor: sys, Data: map[string]any{"alertRuleId": rule, "name": name, "severity": "warning",
					"message": truncate(msg, 500)}})
		case !failed && wasFailing:
			ev = append(ev, db.Event{Type: "alert.resolved", TeamID: p.TeamID, ProjectID: &p.ID, EnvironmentID: envID,
				Actor: sys, Data: map[string]any{"alertRuleId": rule, "name": name}})
		}
	}
	for _, e := range ev {
		if _, err := r.Store.Events.Insert(ctx, e); err != nil {
			r.log().Error("job event", "type", e.Type, "job", st.job.ID, "err", err)
		}
	}
}

// previousFinished is the status of the newest finished, non-skipped run
// before runID ("" when none).
func (r *Runner) previousFinished(ctx context.Context, jobID, runID string) (string, error) {
	var s string
	err := r.Store.Pool.QueryRow(ctx, `SELECT status FROM job_runs WHERE job_id = $1 AND id < $2
		AND status NOT IN ('running', 'skipped_overlap') ORDER BY id DESC LIMIT 1`, jobID, runID).Scan(&s)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return s, err
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
