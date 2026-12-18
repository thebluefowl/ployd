// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"errors"
	"time"
)

// Job is a scheduled or on-demand task of a project.
type Job struct {
	ID             string    `db:"id"`
	ProjectID      string    `db:"project_id"`
	Name           string    `db:"name"`
	Type           string    `db:"type"`
	Schedule       *string   `db:"schedule"`
	TimeZone       string    `db:"time_zone"`
	Path           *string   `db:"path"`
	Method         string    `db:"method"`
	Command        *string   `db:"command"`
	TimeoutSeconds int       `db:"timeout_seconds"`
	Retries        int       `db:"retries"`
	Enabled        bool      `db:"enabled"`
	DefinedInRepo  bool      `db:"defined_in_repo"`
	CreatedAt      time.Time `db:"created_at"`
	UpdatedAt      time.Time `db:"updated_at"`
}

// JobRepo stores jobs.
type JobRepo struct{ base }

func jobDefaults(j Job) Job {
	if j.TimeZone == "" {
		j.TimeZone = "UTC"
	}
	if j.Method == "" {
		j.Method = "GET"
	}
	if j.TimeoutSeconds == 0 {
		j.TimeoutSeconds = 300
	}
	return j
}

// Create inserts j; an empty ID gets a new one; empty TimeZone, Method and
// TimeoutSeconds get UTC, GET and 300.
func (r *JobRepo) Create(ctx context.Context, j Job) (Job, error) {
	j = jobDefaults(j)
	return one[Job](ctx, r.db, insertSQL("jobs", []string{"id", "project_id", "name", "type", "schedule", "time_zone", "path",
		"method", "command", "timeout_seconds", "retries", "enabled", "defined_in_repo"}, colsOf[Job]()),
		idOr(j.ID, PrefixJob), j.ProjectID, j.Name, j.Type, j.Schedule, j.TimeZone, j.Path, j.Method, j.Command,
		j.TimeoutSeconds, j.Retries, j.Enabled, j.DefinedInRepo)
}

// Get returns the job with id.
func (r *JobRepo) Get(ctx context.Context, id string) (Job, error) {
	return one[Job](ctx, r.db, `SELECT `+colsOf[Job]()+` FROM jobs WHERE id = $1`, id)
}

// ListByProject lists a project's jobs by name.
func (r *JobRepo) ListByProject(ctx context.Context, projectID string) ([]Job, error) {
	return many[Job](ctx, r.db, `SELECT `+colsOf[Job]()+` FROM jobs WHERE project_id = $1 ORDER BY name`, projectID)
}

// ListEnabled lists every enabled scheduled job (the scheduler's input).
func (r *JobRepo) ListEnabled(ctx context.Context) ([]Job, error) {
	return many[Job](ctx, r.db, `SELECT `+colsOf[Job]()+` FROM jobs WHERE enabled AND schedule IS NOT NULL ORDER BY id`)
}

// Update writes the job's editable fields.
func (r *JobRepo) Update(ctx context.Context, j Job) (Job, error) {
	j = jobDefaults(j)
	return one[Job](ctx, r.db, `UPDATE jobs SET schedule = $2, time_zone = $3, path = $4, method = $5, command = $6,
		timeout_seconds = $7, retries = $8, enabled = $9, defined_in_repo = $10, updated_at = now()
		WHERE id = $1 RETURNING `+colsOf[Job](), j.ID, j.Schedule, j.TimeZone, j.Path, j.Method, j.Command,
		j.TimeoutSeconds, j.Retries, j.Enabled, j.DefinedInRepo)
}

// GetByName returns a project's job by name.
func (r *JobRepo) GetByName(ctx context.Context, projectID, name string) (Job, error) {
	return one[Job](ctx, r.db, `SELECT `+colsOf[Job]()+` FROM jobs WHERE project_id = $1 AND name = $2`, projectID, name)
}

// UpsertFromRepo writes a job defined in ployd.toml: inserted, or the row
// of the same name (a dashboard job included) takes the repo's definition.
// Enabled is kept on an existing row (pausing a repo job survives deploys).
func (r *JobRepo) UpsertFromRepo(ctx context.Context, j Job) (Job, error) {
	j = jobDefaults(j)
	return one[Job](ctx, r.db, `INSERT INTO jobs (id, project_id, name, type, schedule, time_zone, path, method, command,
		timeout_seconds, retries, enabled, defined_in_repo)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, true, true)
		ON CONFLICT (project_id, name) DO UPDATE SET type = EXCLUDED.type, schedule = EXCLUDED.schedule,
			time_zone = EXCLUDED.time_zone, path = EXCLUDED.path, method = EXCLUDED.method,
			command = EXCLUDED.command, timeout_seconds = EXCLUDED.timeout_seconds, retries = EXCLUDED.retries,
			defined_in_repo = true, updated_at = now()
		WHERE (jobs.type, jobs.schedule, jobs.time_zone, jobs.path, jobs.method, jobs.command, jobs.timeout_seconds,
			jobs.retries, jobs.defined_in_repo) IS DISTINCT FROM
			(EXCLUDED.type, EXCLUDED.schedule, EXCLUDED.time_zone, EXCLUDED.path, EXCLUDED.method, EXCLUDED.command,
			EXCLUDED.timeout_seconds, EXCLUDED.retries, true)
		RETURNING `+colsOf[Job](),
		idOr(j.ID, PrefixJob), j.ProjectID, j.Name, j.Type, j.Schedule, j.TimeZone, j.Path, j.Method, j.Command,
		j.TimeoutSeconds, j.Retries)
}

// DeleteRepoJobsExcept deletes a project's ployd.toml jobs whose names are
// not in keep, returning the deleted IDs.
func (r *JobRepo) DeleteRepoJobsExcept(ctx context.Context, projectID string, keep []string) ([]string, error) {
	if keep == nil {
		keep = []string{}
	}
	type row struct {
		ID string `db:"id"`
	}
	rows, err := many[row](ctx, r.db, `DELETE FROM jobs WHERE project_id = $1 AND defined_in_repo
		AND NOT (name = ANY($2)) RETURNING id`, projectID, keep)
	out := make([]string, 0, len(rows))
	for _, v := range rows {
		out = append(out, v.ID)
	}
	return out, err
}

// Delete removes a job and its runs.
func (r *JobRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM jobs WHERE id = $1`, id)
}

// JobRun is one run of a job.
type JobRun struct {
	ID            string     `db:"id"`
	JobID         string     `db:"job_id"`
	ReleaseID     *string    `db:"release_id"`
	Status        string     `db:"status"`
	Trigger       string     `db:"trigger"`
	StartedBy     *string    `db:"started_by"`
	StartedAt     time.Time  `db:"started_at"`
	FinishedAt    *time.Time `db:"finished_at"`
	ExitCode      *int       `db:"exit_code"`
	HTTPStatus    *int       `db:"http_status"`
	ResponseBytes *int64     `db:"response_bytes"`
	// DurationMs, ResponseExcerpt (first 4 KiB of the body), Error and
	// Attempts are HTTP job fields (migration 00090).
	DurationMs      *int64  `db:"duration_ms"`
	ResponseExcerpt *string `db:"response_excerpt"`
	Error           *string `db:"error"`
	Attempts        int     `db:"attempts"`
	// KubeJobUID, LogKey and LogTail are command job fields (migration
	// 00140): the Kubernetes Job that is the run, where its whole output
	// is stored and the end of it.
	KubeJobUID *string `db:"kube_job_uid"`
	LogKey     *string `db:"log_key"`
	LogTail    *string `db:"log_tail"`
}

// JobRunRepo stores job runs.
type JobRunRepo struct{ base }

// Create inserts a run (status "running" when empty).
func (r *JobRunRepo) Create(ctx context.Context, jr JobRun) (JobRun, error) {
	if jr.Status == "" {
		jr.Status = "running"
	}
	if jr.StartedAt.IsZero() {
		jr.StartedAt = time.Now()
	}
	return one[JobRun](ctx, r.db, insertSQL("job_runs", []string{"id", "job_id", "release_id", "status", "trigger",
		"started_by", "started_at", "kube_job_uid"}, colsOf[JobRun]()),
		idOr(jr.ID, PrefixJobRun), jr.JobID, jr.ReleaseID, jr.Status, jr.Trigger, jr.StartedBy, jr.StartedAt, jr.KubeJobUID)
}

// ClaimKubeJob returns the run of the Kubernetes Job with uid, inserting
// jr (with that uid) when there is none yet; created says which. A
// command job's scheduled run is recorded this way, once however often
// the operator sees its Job.
func (r *JobRunRepo) ClaimKubeJob(ctx context.Context, uid string, jr JobRun) (run JobRun, created bool, err error) {
	if jr.Status == "" {
		jr.Status = "running"
	}
	if jr.StartedAt.IsZero() {
		jr.StartedAt = time.Now()
	}
	run, err = one[JobRun](ctx, r.db, `INSERT INTO job_runs (id, job_id, release_id, status, trigger, started_by,
		started_at, kube_job_uid) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (kube_job_uid) DO NOTHING RETURNING `+colsOf[JobRun](),
		idOr(jr.ID, PrefixJobRun), jr.JobID, jr.ReleaseID, jr.Status, jr.Trigger, jr.StartedBy, jr.StartedAt, uid)
	if err == nil {
		return run, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return run, false, err
	}
	run, err = one[JobRun](ctx, r.db, `SELECT `+colsOf[JobRun]()+` FROM job_runs WHERE kube_job_uid = $1`, uid)
	return run, false, err
}

// SetKubeJob records the Kubernetes Job of a run started by ID (a "run
// now") and the release it runs (nil keeps the one recorded); a run that
// already has a Job keeps it.
func (r *JobRunRepo) SetKubeJob(ctx context.Context, id, uid string, releaseID *string) error {
	_, err := r.db.Exec(ctx, `UPDATE job_runs SET kube_job_uid = $2, release_id = COALESCE($3, release_id)
		WHERE id = $1 AND kube_job_uid IS NULL`, id, uid, releaseID)
	return err
}

// Running lists a job's runs still running, oldest first.
func (r *JobRunRepo) Running(ctx context.Context, jobID string) ([]JobRun, error) {
	return many[JobRun](ctx, r.db, `SELECT `+colsOf[JobRun]()+` FROM job_runs WHERE job_id = $1
		AND status = 'running' ORDER BY id`, jobID)
}

// Get returns the run with id.
func (r *JobRunRepo) Get(ctx context.Context, id string) (JobRun, error) {
	return one[JobRun](ctx, r.db, `SELECT `+colsOf[JobRun]()+` FROM job_runs WHERE id = $1`, id)
}

// Finish records how a run ended.
func (r *JobRunRepo) Finish(ctx context.Context, jr JobRun) (JobRun, error) {
	return one[JobRun](ctx, r.db, `UPDATE job_runs SET status = $2, finished_at = $3, exit_code = $4, http_status = $5,
		response_bytes = $6, duration_ms = $7, response_excerpt = $8, error = $9, attempts = $10,
		log_key = $11, log_tail = $12
		WHERE id = $1 RETURNING `+colsOf[JobRun](),
		jr.ID, jr.Status, jr.FinishedAt, jr.ExitCode, jr.HTTPStatus, jr.ResponseBytes, jr.DurationMs,
		jr.ResponseExcerpt, jr.Error, jr.Attempts, jr.LogKey, jr.LogTail)
}

// Latest returns a job's newest run, or ErrNotFound.
func (r *JobRunRepo) Latest(ctx context.Context, jobID string) (JobRun, error) {
	return one[JobRun](ctx, r.db, `SELECT `+colsOf[JobRun]()+` FROM job_runs WHERE job_id = $1
		ORDER BY id DESC LIMIT 1`, jobID)
}

// DeleteStartedBefore deletes runs started before t (history retention)
// and returns how many went.
func (r *JobRunRepo) DeleteStartedBefore(ctx context.Context, t time.Time) (int64, error) {
	tag, err := r.db.Exec(ctx, `DELETE FROM job_runs WHERE started_at < $1`, t)
	return tag.RowsAffected(), err
}

// ListByJob returns a page of a job's runs, newest first.
func (r *JobRunRepo) ListByJob(ctx context.Context, jobID string, p Page) ([]JobRun, string, error) {
	l := p.limit()
	items, err := many[JobRun](ctx, r.db, `SELECT `+colsOf[JobRun]()+` FROM job_runs
		WHERE job_id = $1 AND ($2 = '' OR id < $2) ORDER BY id DESC LIMIT $3`, jobID, p.After, l)
	return items, next(items, l, func(v JobRun) string { return v.ID }), err
}

// DBConnection is a team's external database. URL is plaintext in Go and
// sealed in the table.
type DBConnection struct {
	ID            string     `db:"id"`
	TeamID        string     `db:"team_id"`
	Name          string     `db:"name"`
	Engine        string     `db:"engine"`
	TLSMode       string     `db:"tls_mode"`
	LastCheckAt   *time.Time `db:"last_check_at"`
	LastCheckOK   *bool      `db:"last_check_ok"`
	LastCheckNote *string    `db:"last_check_note"`
	CreatedAt     time.Time  `db:"created_at"`
	UpdatedAt     time.Time  `db:"updated_at"`
	URL           string     `db:"-"`
}

// ProjectDBLink exposes a DB connection to a project as an env var.
type ProjectDBLink struct {
	ProjectID      string    `db:"project_id"`
	DBConnectionID string    `db:"db_connection_id"`
	EnvVarName     string    `db:"env_var_name"`
	Scopes         []string  `db:"scopes"`
	CreatedAt      time.Time `db:"created_at"`
}

// DBConnectionRepo stores external database connections and their links.
type DBConnectionRepo struct{ base }

func dbcAAD(id string) string { return "db_connections.url_encrypted:" + id }

// Create inserts c with its plaintext URL.
func (r *DBConnectionRepo) Create(ctx context.Context, c DBConnection) (DBConnection, error) {
	c.ID = idOr(c.ID, PrefixDBConnection)
	if c.TLSMode == "" {
		c.TLSMode = "require"
	}
	sealed, err := r.seal(ctx, c.URL, dbcAAD(c.ID))
	if err != nil {
		return DBConnection{}, err
	}
	out, err := one[DBConnection](ctx, r.db, insertSQL("db_connections", []string{"id", "team_id", "name", "engine",
		"url_encrypted", "tls_mode"}, colsOf[DBConnection]()), c.ID, c.TeamID, c.Name, c.Engine, sealed, c.TLSMode)
	out.URL = c.URL
	return out, err
}

// Get returns a connection with its decrypted URL.
func (r *DBConnectionRepo) Get(ctx context.Context, id string) (DBConnection, error) {
	type row struct {
		DBConnection
		Sealed []byte `db:"url_encrypted"`
	}
	v, err := one[row](ctx, r.db, `SELECT `+colsOf[DBConnection]()+`, url_encrypted FROM db_connections WHERE id = $1`, id)
	if err != nil {
		return DBConnection{}, err
	}
	c := v.DBConnection
	if c.URL, err = r.open(ctx, v.Sealed, dbcAAD(c.ID)); err != nil {
		return DBConnection{}, err
	}
	return c, nil
}

// ListByTeam lists a team's connections without URLs.
func (r *DBConnectionRepo) ListByTeam(ctx context.Context, teamID string) ([]DBConnection, error) {
	return many[DBConnection](ctx, r.db, `SELECT `+colsOf[DBConnection]()+` FROM db_connections WHERE team_id = $1 ORDER BY name`, teamID)
}

// RecordCheck stores the result of a connection check.
func (r *DBConnectionRepo) RecordCheck(ctx context.Context, id string, ok bool, note *string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE db_connections SET last_check_at = $2, last_check_ok = $3, last_check_note = $4
		WHERE id = $1`, id, at, ok, note)
}

// Delete removes a connection and its links.
func (r *DBConnectionRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM db_connections WHERE id = $1`, id)
}

// Link exposes a connection to a project.
func (r *DBConnectionRepo) Link(ctx context.Context, l ProjectDBLink) (ProjectDBLink, error) {
	if l.Scopes == nil {
		l.Scopes = []string{}
	}
	return one[ProjectDBLink](ctx, r.db, insertSQL("project_db_links", []string{"project_id", "db_connection_id",
		"env_var_name", "scopes"}, colsOf[ProjectDBLink]()), l.ProjectID, l.DBConnectionID, l.EnvVarName, l.Scopes)
}

// LinksByProject lists a project's links.
func (r *DBConnectionRepo) LinksByProject(ctx context.Context, projectID string) ([]ProjectDBLink, error) {
	return many[ProjectDBLink](ctx, r.db, `SELECT `+colsOf[ProjectDBLink]()+` FROM project_db_links
		WHERE project_id = $1 ORDER BY env_var_name`, projectID)
}

// Unlink removes a link.
func (r *DBConnectionRepo) Unlink(ctx context.Context, projectID, connID, envVarName string) error {
	return execOne(ctx, r.db, `DELETE FROM project_db_links WHERE project_id = $1 AND db_connection_id = $2
		AND env_var_name = $3`, projectID, connID, envVarName)
}

// Workflow is a team automation graph (Phase 4; minimal repository).
type Workflow struct {
	ID        string         `db:"id"`
	TeamID    string         `db:"team_id"`
	Name      string         `db:"name"`
	Graph     map[string]any `db:"graph"`
	Trigger   map[string]any `db:"trigger"`
	Enabled   bool           `db:"enabled"`
	CreatedAt time.Time      `db:"created_at"`
	UpdatedAt time.Time      `db:"updated_at"`
}

// WorkflowRun is one run of a workflow.
type WorkflowRun struct {
	ID         string         `db:"id"`
	WorkflowID string         `db:"workflow_id"`
	Status     string         `db:"status"`
	Input      map[string]any `db:"input"`
	Output     map[string]any `db:"output"`
	StartedAt  time.Time      `db:"started_at"`
	FinishedAt *time.Time     `db:"finished_at"`
}

// WorkflowRepo stores workflows and runs. Minimal: the workflow engine
// (Phase 4) extends it.
type WorkflowRepo struct{ base }

func emptyIfNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// Create inserts w.
func (r *WorkflowRepo) Create(ctx context.Context, w Workflow) (Workflow, error) {
	return one[Workflow](ctx, r.db, insertSQL("workflows", []string{"id", "team_id", "name", "graph", "trigger", "enabled"},
		colsOf[Workflow]()), idOr(w.ID, PrefixWorkflow), w.TeamID, w.Name, emptyIfNil(w.Graph), emptyIfNil(w.Trigger), w.Enabled)
}

// Get returns the workflow with id.
func (r *WorkflowRepo) Get(ctx context.Context, id string) (Workflow, error) {
	return one[Workflow](ctx, r.db, `SELECT `+colsOf[Workflow]()+` FROM workflows WHERE id = $1`, id)
}

// CreateRun inserts a run.
func (r *WorkflowRepo) CreateRun(ctx context.Context, run WorkflowRun) (WorkflowRun, error) {
	if run.Status == "" {
		run.Status = "running"
	}
	return one[WorkflowRun](ctx, r.db, insertSQL("workflow_runs", []string{"id", "workflow_id", "status", "input"},
		colsOf[WorkflowRun]()), idOr(run.ID, PrefixWorkflowRun), run.WorkflowID, run.Status, emptyIfNil(run.Input))
}

// GetRun returns the run with id.
func (r *WorkflowRepo) GetRun(ctx context.Context, id string) (WorkflowRun, error) {
	return one[WorkflowRun](ctx, r.db, `SELECT `+colsOf[WorkflowRun]()+` FROM workflow_runs WHERE id = $1`, id)
}

// AlertRule fires when Expression crosses Threshold (Phase 3; minimal).
type AlertRule struct {
	ID         string         `db:"id"`
	TeamID     string         `db:"team_id"`
	ProjectID  *string        `db:"project_id"`
	Name       string         `db:"name"`
	Expression string         `db:"expression"`
	Threshold  *float64       `db:"threshold"`
	Channel    map[string]any `db:"channel"`
	Enabled    bool           `db:"enabled"`
	CreatedAt  time.Time      `db:"created_at"`
	UpdatedAt  time.Time      `db:"updated_at"`
}

// AlertEvent is one firing of a rule.
type AlertEvent struct {
	ID          int64          `db:"id"`
	AlertRuleID string         `db:"alert_rule_id"`
	FiredAt     time.Time      `db:"fired_at"`
	ResolvedAt  *time.Time     `db:"resolved_at"`
	Details     map[string]any `db:"details"`
}

// AlertRepo stores alert rules and events. Minimal: the alerting package
// (Phase 3) extends it.
type AlertRepo struct{ base }

// CreateRule inserts a rule.
func (r *AlertRepo) CreateRule(ctx context.Context, a AlertRule) (AlertRule, error) {
	return one[AlertRule](ctx, r.db, insertSQL("alert_rules", []string{"id", "team_id", "project_id", "name", "expression",
		"threshold", "channel", "enabled"}, colsOf[AlertRule]()), idOr(a.ID, PrefixAlertRule), a.TeamID, a.ProjectID,
		a.Name, a.Expression, a.Threshold, emptyIfNil(a.Channel), a.Enabled)
}

// GetRule returns the rule with id.
func (r *AlertRepo) GetRule(ctx context.Context, id string) (AlertRule, error) {
	return one[AlertRule](ctx, r.db, `SELECT `+colsOf[AlertRule]()+` FROM alert_rules WHERE id = $1`, id)
}

// Fire records a firing.
func (r *AlertRepo) Fire(ctx context.Context, ruleID string, details map[string]any) (AlertEvent, error) {
	return one[AlertEvent](ctx, r.db, `INSERT INTO alert_events (alert_rule_id, details) VALUES ($1, $2)
		RETURNING `+colsOf[AlertEvent](), ruleID, emptyIfNil(details))
}

// Resolve marks a firing resolved.
func (r *AlertRepo) Resolve(ctx context.Context, id int64, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE alert_events SET resolved_at = $2 WHERE id = $1 AND resolved_at IS NULL`, id, at)
}
