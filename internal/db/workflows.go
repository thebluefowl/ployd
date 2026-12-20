// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"fmt"
	"time"
)

// StepRun is one attempt of one step of a workflow run; Step is the step's
// id in the definition. Input, Output and Error are stored redacted.
type StepRun struct {
	ID            int64          `db:"id"`
	WorkflowRunID string         `db:"workflow_run_id"`
	Step          string         `db:"step"`
	Status        string         `db:"status"` // running, succeeded, failed
	Input         map[string]any `db:"input"`
	Output        map[string]any `db:"output"`
	StartedAt     time.Time      `db:"started_at"`
	FinishedAt    *time.Time     `db:"finished_at"`
	Attempt       int            `db:"attempt"`
	Error         *string        `db:"error"`
}

func wfSecretAAD(workflowID, name string) string {
	return "workflow_secrets.value_encrypted:" + workflowID + ":" + name
}

// Update saves w's name, graph, trigger and enabled flag; the version goes
// up when the graph or trigger changed.
func (r *WorkflowRepo) Update(ctx context.Context, w Workflow) (Workflow, error) {
	return one[Workflow](ctx, r.db, `UPDATE workflows SET name = $2, graph = $3, trigger = $4, enabled = $5,
		version = version + CASE WHEN graph IS DISTINCT FROM $3::jsonb OR trigger IS DISTINCT FROM $4::jsonb THEN 1 ELSE 0 END,
		updated_at = now() WHERE id = $1 RETURNING `+colsOf[Workflow](),
		w.ID, w.Name, emptyIfNil(w.Graph), emptyIfNil(w.Trigger), w.Enabled)
}

// Delete removes a workflow with its runs and secrets.
func (r *WorkflowRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM workflows WHERE id = $1`, id)
}

// ListByTeam returns a team's workflows by name.
func (r *WorkflowRepo) ListByTeam(ctx context.Context, teamID string) ([]Workflow, error) {
	return many[Workflow](ctx, r.db, `SELECT `+colsOf[Workflow]()+` FROM workflows WHERE team_id = $1 ORDER BY name`, teamID)
}

// ListEnabled returns the enabled workflows whose trigger type is kind, of
// one team when teamID is not empty.
func (r *WorkflowRepo) ListEnabled(ctx context.Context, kind, teamID string) ([]Workflow, error) {
	return many[Workflow](ctx, r.db, `SELECT `+colsOf[Workflow]()+` FROM workflows
		WHERE enabled AND trigger->>'type' = $1 AND ($2 = '' OR team_id = $2)`, kind, teamID)
}

// SetSecrets makes names the workflow's secrets. A non-empty value is
// sealed and stored; an empty value keeps the stored one (and is
// ErrInvalid when there is none); stored names not in values are deleted.
func (r *WorkflowRepo) SetSecrets(ctx context.Context, workflowID string, values map[string]string) error {
	names := make([]string, 0, len(values))
	for name, v := range values {
		names = append(names, name)
		if v == "" {
			continue
		}
		sealed, err := r.seal(ctx, v, wfSecretAAD(workflowID, name))
		if err != nil {
			return err
		}
		if _, err := r.db.Exec(ctx, `INSERT INTO workflow_secrets (workflow_id, name, value_encrypted) VALUES ($1, $2, $3)
			ON CONFLICT (workflow_id, name) DO UPDATE SET value_encrypted = EXCLUDED.value_encrypted`,
			workflowID, name, sealed); err != nil {
			return mapErr(err)
		}
	}
	if _, err := r.db.Exec(ctx, `DELETE FROM workflow_secrets WHERE workflow_id = $1 AND NOT (name = ANY($2))`,
		workflowID, names); err != nil {
		return mapErr(err)
	}
	have, err := r.SecretNames(ctx, workflowID)
	if err != nil {
		return err
	}
	if len(have) != len(names) {
		return fmt.Errorf("%w: a secret without a value has no stored value to keep", ErrInvalid)
	}
	return nil
}

// SecretNames lists the workflow's secret names.
func (r *WorkflowRepo) SecretNames(ctx context.Context, workflowID string) ([]string, error) {
	rows, err := r.db.Query(ctx, `SELECT name FROM workflow_secrets WHERE workflow_id = $1 ORDER BY name`, workflowID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Secrets returns the workflow's secrets, decrypted.
func (r *WorkflowRepo) Secrets(ctx context.Context, workflowID string) (map[string]string, error) {
	rows, err := r.db.Query(ctx, `SELECT name, value_encrypted FROM workflow_secrets WHERE workflow_id = $1`, workflowID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	sealed := map[string][]byte{}
	for rows.Next() {
		var n string
		var b []byte
		if err := rows.Scan(&n, &b); err != nil {
			return nil, err
		}
		sealed[n] = b
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(sealed))
	for n, b := range sealed {
		v, err := r.open(ctx, b, wfSecretAAD(workflowID, n))
		if err != nil {
			return nil, err
		}
		out[n] = v
	}
	return out, nil
}

// ListRuns returns a page of a workflow's runs, newest first.
func (r *WorkflowRepo) ListRuns(ctx context.Context, workflowID string, p Page) ([]WorkflowRun, string, error) {
	l := p.limit()
	items, err := many[WorkflowRun](ctx, r.db, `SELECT `+colsOf[WorkflowRun]()+` FROM workflow_runs
		WHERE workflow_id = $1 AND ($2 = '' OR id < $2) ORDER BY id DESC LIMIT $3`, workflowID, p.After, l)
	return items, next(items, l, func(v WorkflowRun) string { return v.ID }), err
}

// FinishRun ends a run that is still running; error is the run's error
// ("" for none). It reports false when the run had already finished.
func (r *WorkflowRepo) FinishRun(ctx context.Context, id, status string, output map[string]any, errMsg string) (bool, error) {
	var e *string
	if errMsg != "" {
		e = &errMsg
	}
	tag, err := r.db.Exec(ctx, `UPDATE workflow_runs SET status = $2, output = $3, error = $4, finished_at = now()
		WHERE id = $1 AND status = 'running'`, id, status, output, e)
	return tag.RowsAffected() == 1, mapErr(err)
}

// BeginStepRun records the start of an attempt (a repeated start of the
// same attempt, after a crash, resets it).
func (r *WorkflowRepo) BeginStepRun(ctx context.Context, s StepRun) (StepRun, error) {
	return one[StepRun](ctx, r.db, `INSERT INTO step_runs (workflow_run_id, step, attempt, input) VALUES ($1, $2, $3, $4)
		ON CONFLICT (workflow_run_id, step, attempt) DO UPDATE SET status = 'running', input = EXCLUDED.input,
		output = NULL, error = NULL, started_at = now(), finished_at = NULL RETURNING `+colsOf[StepRun](),
		s.WorkflowRunID, s.Step, s.Attempt, emptyIfNil(s.Input))
}

// FinishStepRun records an attempt's result (status succeeded or failed).
func (r *WorkflowRepo) FinishStepRun(ctx context.Context, id int64, status string, output map[string]any, errMsg string) error {
	var e *string
	if errMsg != "" {
		e = &errMsg
	}
	return execOne(ctx, r.db, `UPDATE step_runs SET status = $2, output = $3, error = $4, finished_at = now()
		WHERE id = $1`, id, status, output, e)
}

// ListStepRuns returns every attempt of a run, in the order they started.
func (r *WorkflowRepo) ListStepRuns(ctx context.Context, runID string) ([]StepRun, error) {
	return many[StepRun](ctx, r.db, `SELECT `+colsOf[StepRun]()+` FROM step_runs WHERE workflow_run_id = $1 ORDER BY id`, runID)
}

// ListAfterSeq returns events of every team with Seq > afterSeq, oldest
// first, at most limit (default 100).
func (r *EventRepo) ListAfterSeq(ctx context.Context, afterSeq int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return many[Event](ctx, r.db, `SELECT `+colsOf[Event]()+` FROM events WHERE seq > $1 ORDER BY seq LIMIT $2`, afterSeq, limit)
}

// SeqSince returns the Seq just before the first event that occurred at or
// after t, or the newest Seq (0 for none) when no event did: where a
// consumer that missed t onward resumes.
func (r *EventRepo) SeqSince(ctx context.Context, t time.Time) (int64, error) {
	var seq int64
	err := r.db.QueryRow(ctx, `SELECT coalesce((SELECT min(seq) - 1 FROM events WHERE occurred_at >= $1),
		(SELECT coalesce(max(seq), 0) FROM events))`, t).Scan(&seq)
	return seq, mapErr(err)
}
