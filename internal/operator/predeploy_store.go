// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
)

// PreDeployRecord is what deploy.pre.finished says about a release's
// pre-deploy command.
type PreDeployRecord struct {
	TeamID        string
	ProjectID     string
	EnvironmentID string
	Release       ReleaseRow
	// Status is succeeded, failed or timed_out.
	Status       string
	Command      string
	ExitCode     *int32
	Duration     time.Duration
	LogKey       string
	Log          string
	LogTruncated bool
}

// RecordPreDeploy writes deploy.pre.finished, once per release: the event
// is also the record that the command ran, so it never runs twice.
func (s *Store) RecordPreDeploy(ctx context.Context, r PreDeployRecord) (bool, error) {
	data := map[string]any{"releaseId": r.Release.ID, "status": r.Status, "command": r.Command,
		"durationMs": r.Duration.Milliseconds(), "log": r.Log, "logTruncated": r.LogTruncated}
	if r.ExitCode != nil {
		data["exitCode"] = *r.ExitCode
	}
	if r.LogKey != "" {
		data["logKey"] = r.LogKey
	}
	if r.Release.BuildID != nil {
		data["buildId"] = *r.Release.BuildID
	}
	if r.Release.CommitSHA != nil {
		data["commitSha"] = *r.Release.CommitSHA
	}
	tag, err := s.DB.Pool.Exec(ctx, `INSERT INTO events (id, type, team_id, project_id, environment_id, actor, data)
		SELECT $1, 'deploy.pre.finished', $2, $3, $4, $5, $6
		WHERE NOT EXISTS (SELECT 1 FROM events WHERE type = 'deploy.pre.finished' AND data->>'releaseId' = $7)`,
		db.NewID(db.PrefixEvent), r.TeamID, r.ProjectID, r.EnvironmentID,
		db.EventActor{Type: "system", Name: "ployd-operator"}, data, r.Release.ID)
	if err != nil {
		return false, fmt.Errorf("insert deploy.pre.finished: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// PreDeployOutcome reads a release's recorded pre-deploy outcome: its
// status and, when it did not succeed, the deploy.failed message.
func (s *Store) PreDeployOutcome(ctx context.Context, releaseID string) (status, message string, found bool, err error) {
	var exit *int64
	var last string
	err = s.DB.Pool.QueryRow(ctx, `SELECT data->>'status', (data->>'exitCode')::bigint, COALESCE(data->>'log', '')
		FROM events WHERE type = 'deploy.pre.finished' AND data->>'releaseId' = $1
		ORDER BY occurred_at LIMIT 1`, releaseID).Scan(&status, &exit, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if status != PreSucceeded {
		var code *int32
		if exit != nil {
			c := int32(*exit) //nolint:gosec // an exit code
			code = &c
		}
		message = describe(status, code, 0)
	}
	return status, message, true, nil
}
