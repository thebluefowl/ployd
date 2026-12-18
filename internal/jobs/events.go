// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
)

// Emit writes job.run.finished for a finished (or skipped) run of job and,
// when the job's health changed with it, alert.fired (the first failing run
// after a success, or the first run at all) or alert.resolved (the first
// success after a failure). HTTP runs (Runner) and command runs
// (ployd-operator) share it, so a failing job alerts the same way whatever
// its type. environmentID is the environment the run used ("" when none);
// by is who started it. Failures are logged, never returned: the run is
// already recorded.
func Emit(ctx context.Context, store *db.Store, log *slog.Logger, job db.Job, run db.JobRun, environmentID string, by Actor) {
	ctx = context.WithoutCancel(ctx)
	if log == nil {
		log = slog.Default()
	}
	p, err := store.Projects.Get(ctx, job.ProjectID)
	if err != nil {
		log.Error("job event: project", "job", job.ID, "err", err)
		return
	}
	data := map[string]any{"jobId": job.ID, "runId": run.ID, "status": run.Status, "durationMs": deref(run.DurationMs)}
	if run.HTTPStatus != nil {
		data["httpStatus"] = *run.HTTPStatus
	}
	if run.ExitCode != nil {
		data["exitCode"] = *run.ExitCode
	}
	if run.ReleaseID != nil {
		data["releaseId"] = *run.ReleaseID
	}
	actor := db.EventActor{Type: by.Type, ID: by.ID, Name: by.Name}
	var envID *string
	if environmentID != "" {
		envID = &environmentID
	}
	ev := []db.Event{{Type: "job.run.finished", TeamID: p.TeamID, ProjectID: &p.ID, EnvironmentID: envID,
		Actor: actor, Data: data}}
	if run.Status != StatusSkippedOverlap {
		prev, err := previousFinished(ctx, store, job.ID, run.ID)
		if err != nil {
			log.Warn("job event: previous run", "job", job.ID, "err", err)
		}
		failed := run.Status == StatusFailed || run.Status == StatusTimedOut
		wasFailing := prev == StatusFailed || prev == StatusTimedOut
		rule := "job-failed:" + job.ID
		name := "Job " + job.Name + " failed"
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
		if _, err := store.Events.Insert(ctx, e); err != nil {
			log.Error("job event", "type", e.Type, "job", job.ID, "err", err)
		}
	}
}

// previousFinished is the status of the newest finished, non-skipped run
// before runID ("" when none).
func previousFinished(ctx context.Context, store *db.Store, jobID, runID string) (string, error) {
	var s string
	err := store.Pool.QueryRow(ctx, `SELECT status FROM job_runs WHERE job_id = $1 AND id < $2
		AND status NOT IN ('running', 'skipped_overlap') ORDER BY id DESC LIMIT 1`, jobID, runID).Scan(&s)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return s, err
}
