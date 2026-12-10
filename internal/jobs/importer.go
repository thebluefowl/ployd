// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thebluefowl/ployd/internal/db"
)

// RepoJob is one ployd.toml [[jobs]] entry as the build plan writes it
// into a release's resolved config (internal/build/plan.Job).
type RepoJob struct {
	Name     string `json:"name"`
	Schedule string `json:"schedule,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	Path     string `json:"path,omitempty"`
	Method   string `json:"method,omitempty"`
	Command  string `json:"command,omitempty"`
	Timeout  string `json:"timeout,omitempty"`
	Retries  *int   `json:"retries,omitempty"`
}

// ImportResult says what an import changed.
type ImportResult struct {
	ReleaseID string
	Upserted  []string // job IDs created or changed
	Deleted   []string // job IDs removed
}

// Changed reports whether anything was written.
func (r ImportResult) Changed() bool { return len(r.Upserted)+len(r.Deleted) > 0 }

// ImportRepoJobs makes a project's ployd.toml jobs those of its production
// release: each entry of the release's resolved config "jobs" is created or
// updated as a defined_in_repo job, and repo jobs it no longer lists are
// deleted (a release without "jobs" lists none). Dashboard jobs are left
// alone unless ployd.toml defines one of the same name, which then becomes
// the repo's. Each changed job is queued for the operator (outbox "job"),
// in the same transaction. A project with no production release is left
// alone. When the project then has HTTP jobs its CRON_SECRET is made sure
// of (CronSecret).
func ImportRepoJobs(ctx context.Context, store *db.Store, projectID string) (ImportResult, error) {
	var res ImportResult
	env, err := store.Environments.GetProduction(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && env.CurrentReleaseID == nil) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	rel, err := store.Releases.Get(ctx, *env.CurrentReleaseID)
	if err != nil {
		return res, err
	}
	res.ReleaseID = rel.ID
	var defs []RepoJob
	if raw, ok := rel.ResolvedConfig["jobs"]; ok && raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			return res, err
		}
		if err := json.Unmarshal(b, &defs); err != nil {
			return res, fmt.Errorf("release %s: jobs: %w", rel.ID, err)
		}
	}
	routeTimeout := RouteTimeoutSeconds(rel.ResolvedConfig)
	hasHTTP := false
	err = store.WithTx(ctx, func(r *db.Repos) error {
		res.Upserted, res.Deleted = nil, nil
		names := make([]string, 0, len(defs))
		for _, d := range defs {
			j, err := jobFromRepo(projectID, d, routeTimeout)
			if err != nil {
				return fmt.Errorf("release %s: job %q: %w", rel.ID, d.Name, err)
			}
			names = append(names, j.Name)
			hasHTTP = hasHTTP || j.Type == "http"
			saved, err := r.Jobs.UpsertFromRepo(ctx, j)
			if errors.Is(err, db.ErrNotFound) {
				continue // unchanged
			}
			if err != nil {
				return err
			}
			res.Upserted = append(res.Upserted, saved.ID)
		}
		gone, err := r.Jobs.DeleteRepoJobsExcept(ctx, projectID, names)
		if err != nil {
			return err
		}
		res.Deleted = gone
		for _, id := range append(append([]string(nil), res.Upserted...), res.Deleted...) {
			if _, err := r.Outbox.Enqueue(ctx, "job", id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	if hasHTTP {
		if _, _, err := CronSecret(ctx, store, projectID); err != nil {
			return res, fmt.Errorf("CRON_SECRET: %w", err)
		}
	}
	return res, nil
}

func jobFromRepo(projectID string, d RepoJob, routeTimeout int) (db.Job, error) {
	j := db.Job{ProjectID: projectID, Name: d.Name, TimeZone: d.Timezone, Method: d.Method, Retries: 1}
	if d.Retries != nil {
		j.Retries = *d.Retries
	}
	if d.Schedule != "" {
		if err := ValidateSchedule(d.Schedule, d.Timezone); err != nil {
			return j, err
		}
		j.Schedule = ptr(d.Schedule)
	}
	switch {
	case d.Path != "":
		j.Type, j.Path = "http", ptr(d.Path)
		j.TimeoutSeconds = routeTimeout
	case d.Command != "":
		j.Type, j.Command = "command", ptr(d.Command)
		j.TimeoutSeconds = 3600
		j.Method = ""
	default:
		return j, errors.New("neither path nor command")
	}
	if d.Timeout != "" {
		t, err := time.ParseDuration(d.Timeout)
		if err != nil {
			return j, err
		}
		j.TimeoutSeconds = max(int(t.Seconds()), 1)
	}
	return j, nil
}

// ImportAll imports every project that has a production release (at
// start, and as a safety net).
func ImportAll(ctx context.Context, store *db.Store) error {
	rows, err := store.Pool.Query(ctx, `SELECT project_id FROM environments
		WHERE kind = 'production' AND current_release_id IS NOT NULL ORDER BY project_id`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if _, err := ImportRepoJobs(ctx, store, id); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}
