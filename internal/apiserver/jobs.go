// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
)

// JobRunner starts a run now (internal/jobs.Runner); the answer is the run
// while its request is still going, or a skipped_overlap run.
type JobRunner interface {
	Start(ctx context.Context, jobID, trigger string, by jobs.Actor) (db.JobRun, error)
}

var jobNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$`)

// errCommandJobs: command jobs are WP-19b (Phase 3).
func errCommandJobs() error {
	return &apiError{http.StatusNotImplemented, "not_implemented", "command jobs are not available in this release"}
}

// ListJobs implements GET /projects/{project}/jobs.
func (s *Server) ListJobs(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	p := targetFrom(r).Project
	list, err := s.store.Jobs.ListByProject(ctx, p.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.Job, 0, len(list))
	for _, j := range list {
		v, err := s.jobToAPI(ctx, j)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// CreateJob implements POST /projects/{project}/jobs (dashboard jobs).
func (s *Server) CreateJob(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := targetFrom(r).Project
	var in apiv1.JobCreate
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Type == apiv1.Command {
		s.fail(w, r, errCommandJobs())
		return
	}
	if in.Type != apiv1.Http {
		s.fail(w, r, errBadRequest("type must be http or command"))
		return
	}
	if !jobNameRE.MatchString(in.Name) {
		s.fail(w, r, errBadRequest("name must be lowercase letters, digits and dashes (at most 52)"))
		return
	}
	j := db.Job{ProjectID: p.ID, Name: in.Name, Type: "http", Schedule: in.Schedule, Path: in.Path,
		TimeZone: deref(in.TimeZone), Retries: 0, Enabled: true}
	if in.Method != nil {
		j.Method = string(*in.Method)
	}
	if in.Retries != nil {
		j.Retries = *in.Retries
	}
	if in.TimeoutSeconds != nil {
		j.TimeoutSeconds = *in.TimeoutSeconds
	} else {
		j.TimeoutSeconds = s.routeTimeout(ctx, p.ID)
	}
	if err := checkJob(j); err != nil {
		s.fail(w, r, err)
		return
	}
	var saved db.Job
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		saved, err = rp.Jobs.Create(ctx, j)
		if errors.Is(err, db.ErrConflict) {
			return errConflict("conflict", "a job named "+j.Name+" already exists")
		}
		if err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "job", saved.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "job.create", "job", saved.ID,
			map[string]any{"name": saved.Name, "type": saved.Type, "schedule": deref(saved.Schedule), "path": deref(saved.Path)})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The app checks the bearer token: make sure the project has one now,
	// so it reaches the pods before the first run.
	if _, _, err := jobs.CronSecret(ctx, s.store, p.ID); err != nil {
		s.log.Warn("CRON_SECRET for a new job", "project", p.ID, "err", err)
	}
	out, err := s.jobToAPI(ctx, saved)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// GetJob implements GET /jobs/{job}.
func (s *Server) GetJob(w http.ResponseWriter, r *http.Request, _ apiv1.JobId) {
	out, err := s.jobToAPI(r.Context(), *targetFrom(r).Job)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// UpdateJob implements PATCH /jobs/{job}. A ployd.toml job may only be
// paused or resumed (enabled); its definition is the repo's.
func (s *Server) UpdateJob(w http.ResponseWriter, r *http.Request, _ apiv1.JobId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.JobUpdate
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	j := *t.Job
	if j.DefinedInRepo && (in.Schedule != nil || in.TimeZone != nil || in.Path != nil || in.Method != nil ||
		in.Command != nil || in.TimeoutSeconds != nil || in.Retries != nil) {
		s.fail(w, r, errConflict("defined_in_repo", "this job is defined in ployd.toml: change it there (only enabled can be set here)"))
		return
	}
	if in.Command != nil {
		s.fail(w, r, errCommandJobs())
		return
	}
	if in.Schedule != nil {
		if *in.Schedule == "" {
			j.Schedule = nil
		} else {
			j.Schedule = in.Schedule
		}
	}
	if in.TimeZone != nil {
		j.TimeZone = *in.TimeZone
	}
	if in.Path != nil {
		j.Path = in.Path
	}
	if in.Method != nil {
		j.Method = string(*in.Method)
	}
	if in.TimeoutSeconds != nil {
		j.TimeoutSeconds = *in.TimeoutSeconds
	}
	if in.Retries != nil {
		j.Retries = *in.Retries
	}
	if in.Enabled != nil {
		j.Enabled = *in.Enabled
	}
	if j.Type == "http" {
		if err := checkJob(j); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	var saved db.Job
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if saved, err = rp.Jobs.Update(ctx, j); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "job", saved.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "job.update", "job", saved.ID,
			map[string]any{"name": saved.Name, "enabled": saved.Enabled, "schedule": deref(saved.Schedule)})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out, err := s.jobToAPI(ctx, saved)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteJob implements DELETE /jobs/{job}; ployd.toml jobs go when the
// repo drops them.
func (s *Server) DeleteJob(w http.ResponseWriter, r *http.Request, _ apiv1.JobId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	if t.Job.DefinedInRepo {
		s.fail(w, r, errConflict("defined_in_repo", "this job is defined in ployd.toml: remove it there"))
		return
	}
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Jobs.Delete(ctx, t.Job.ID); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "job", t.Job.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "job.delete", "job", t.Job.ID, map[string]any{"name": t.Job.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListJobRuns implements GET /jobs/{job}/runs, newest first.
func (s *Server) ListJobRuns(w http.ResponseWriter, r *http.Request, _ apiv1.JobId, params apiv1.ListJobRunsParams) {
	runs, next, err := s.store.JobRuns.ListByJob(r.Context(), targetFrom(r).Job.ID, page(params.Cursor, params.Limit))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := apiv1.JobRunList{Items: make([]apiv1.JobRun, 0, len(runs))}
	for _, run := range runs {
		out.Items = append(out.Items, jobRunToAPI(run))
	}
	if next != "" {
		out.NextCursor = &next
	}
	writeJSON(w, http.StatusOK, out)
}

// RunJob implements POST /jobs/{job}/runs: run now. The answer is the run
// while it is going (or skipped_overlap when the previous run still is).
func (s *Server) RunJob(w http.ResponseWriter, r *http.Request, _ apiv1.JobId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	if t.Job.Type != "http" {
		s.fail(w, r, errCommandJobs())
		return
	}
	if s.cfg.Jobs == nil {
		notImplemented(w, "running jobs")
		return
	}
	a := c.Actor()
	run, err := s.cfg.Jobs.Start(ctx, t.Job.ID, jobs.TriggerManual, jobs.Actor{Type: a.Type, ID: a.ID, Name: a.Name})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.audit(ctx, s.store.Repos, c, t.Project.TeamID, "job.run", "job", t.Job.ID,
		map[string]any{"name": t.Job.Name, "runId": run.ID, "status": run.Status})
	writeJSON(w, http.StatusAccepted, jobRunToAPI(run))
}

// GetJobRun implements GET /job-runs/{run}.
func (s *Server) GetJobRun(w http.ResponseWriter, r *http.Request, _ string) {
	writeJSON(w, http.StatusOK, jobRunToAPI(*targetFrom(r).JobRun))
}

// checkJob validates an HTTP job's fields.
func checkJob(j db.Job) error {
	if j.Path == nil || len(*j.Path) == 0 || (*j.Path)[0] != '/' {
		return errBadRequest("path is required and must start with /")
	}
	if j.Method != "" && j.Method != "GET" && j.Method != "POST" {
		return errBadRequest("method must be GET or POST")
	}
	if j.Schedule != nil {
		if err := jobs.ValidateSchedule(*j.Schedule, j.TimeZone); err != nil {
			return errBadRequest(err.Error())
		}
	} else if j.TimeZone != "" {
		if _, err := time.LoadLocation(j.TimeZone); err != nil {
			return errBadRequest("timeZone: " + err.Error())
		}
	}
	if j.TimeoutSeconds < 1 && j.TimeoutSeconds != 0 {
		return errBadRequest("timeoutSeconds must be at least 1")
	}
	if j.Retries < 0 || j.Retries > 5 {
		return errBadRequest("retries must be 0 to 5")
	}
	return nil
}

// routeTimeout is the production release's route timeout, the default for
// a dashboard job's timeout.
func (s *Server) routeTimeout(ctx context.Context, projectID string) int {
	env, err := s.store.Environments.GetProduction(ctx, projectID)
	if err != nil || env.CurrentReleaseID == nil {
		return jobs.DefaultRouteTimeoutSeconds
	}
	rel, err := s.store.Releases.Get(ctx, *env.CurrentReleaseID)
	if err != nil {
		return jobs.DefaultRouteTimeoutSeconds
	}
	return jobs.RouteTimeoutSeconds(rel.ResolvedConfig)
}

func (s *Server) jobToAPI(ctx context.Context, j db.Job) (apiv1.Job, error) {
	method := apiv1.JobMethod(j.Method)
	out := apiv1.Job{Id: j.ID, ProjectId: j.ProjectID, Name: j.Name, Type: apiv1.JobType(j.Type), Schedule: j.Schedule,
		TimeZone: &j.TimeZone, Path: j.Path, Command: j.Command, TimeoutSeconds: j.TimeoutSeconds, Retries: j.Retries,
		Enabled: j.Enabled, DefinedInRepo: &j.DefinedInRepo}
	if j.Type == "http" {
		out.Method = &method
	}
	last, err := s.store.JobRuns.Latest(ctx, j.ID)
	switch {
	case err == nil:
		v := jobRunToAPI(last)
		out.LastRun = &v
	case !errors.Is(err, db.ErrNotFound):
		return out, err
	}
	if j.Enabled && j.Schedule != nil && j.Type == "http" {
		if sched, err := jobs.ParseSchedule(*j.Schedule, j.TimeZone); err == nil {
			next := sched.Next(s.now()).UTC()
			out.NextRunAt = &next
		}
	}
	return out, nil
}

func jobRunToAPI(r db.JobRun) apiv1.JobRun {
	out := apiv1.JobRun{Id: r.ID, JobId: r.JobID, ReleaseId: r.ReleaseID, Status: apiv1.JobRunStatus(r.Status),
		Trigger: apiv1.JobRunTrigger(r.Trigger), TriggeredBy: r.StartedBy, StartedAt: r.StartedAt.UTC(),
		ExitCode: r.ExitCode, HttpStatus: r.HTTPStatus, ResponseBytes: r.ResponseBytes, DurationMs: r.DurationMs,
		ResponseExcerpt: r.ResponseExcerpt, Error: r.Error}
	if r.FinishedAt != nil {
		f := r.FinishedAt.UTC()
		out.FinishedAt = &f
	}
	if r.Status != "running" || r.Attempts > 0 {
		a := r.Attempts
		out.Attempts = &a
	}
	return out
}
