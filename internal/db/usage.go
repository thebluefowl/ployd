// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

// TeamBuildUsage is what a team's build limits are judged on (WP-22).
type TeamBuildUsage struct {
	TeamID  string         `db:"team_id"`
	Quota   map[string]any `db:"quota"`
	Seconds float64        `db:"seconds"`
	Running int            `db:"running"`
	Queued  int            `db:"queued"`
}

const buildUsageSQL = `SELECT t.id AS team_id, t.quota,
	coalesce(sum(extract(epoch FROM coalesce(b.finished_at, now()) - b.started_at))
		FILTER (WHERE b.started_at >= $1), 0)::float8 AS seconds,
	count(*) FILTER (WHERE b.status = 'running')::int AS running,
	count(*) FILTER (WHERE b.status = 'queued')::int AS queued
	FROM teams t LEFT JOIN projects p ON p.team_id = t.id LEFT JOIN builds b ON b.project_id = p.id
	WHERE ($2 = '' OR t.id = $2)
	GROUP BY t.id HAVING count(*) FILTER (WHERE b.status IN ('running', 'queued')) > 0 OR $2 <> ''`

// BuildUsage returns the build seconds since `since`, and the running and
// queued builds, of every team with an active build (or of team when set).
func (r *BuildRepo) BuildUsage(ctx context.Context, since time.Time, team string) ([]TeamBuildUsage, error) {
	return many[TeamBuildUsage](ctx, r.db, buildUsageSQL, since, team)
}

// SetQueueReasons sets the queue reason of every queued build of the teams
// in reasons and clears it on the others.
func (r *BuildRepo) SetQueueReasons(ctx context.Context, reasons map[string]string) error {
	ids := make([]string, 0, len(reasons))
	for id, reason := range reasons {
		ids = append(ids, id)
		if _, err := r.db.Exec(ctx, `UPDATE builds SET queue_reason = $2 WHERE status = 'queued'
			AND queue_reason IS DISTINCT FROM $2 AND project_id IN (SELECT id FROM projects WHERE team_id = $1)`, id, reason); err != nil {
			return mapErr(err)
		}
	}
	_, err := r.db.Exec(ctx, `UPDATE builds SET queue_reason = NULL WHERE status <> 'queued' AND queue_reason IS NOT NULL
		OR status = 'queued' AND queue_reason IS NOT NULL AND project_id NOT IN (SELECT id FROM projects WHERE team_id = ANY($1))`, ids)
	return mapErr(err)
}

// UsageWarningRepo remembers which usage warnings were announced.
type UsageWarningRepo struct{ base }

// Mark records that team's metric crossed threshold percent in period and
// reports whether it is the first time (so the event is sent once).
func (r *UsageWarningRepo) Mark(ctx context.Context, team, period, metric string, threshold int) (bool, error) {
	tag, err := r.db.Exec(ctx, `INSERT INTO usage_warnings (team_id, period, metric, threshold) VALUES ($1, $2, $3, $4)
		ON CONFLICT DO NOTHING`, team, period, metric, threshold)
	return tag.RowsAffected() == 1, mapErr(err)
}

// AuditFilter narrows the audit log; zero fields match everything.
type AuditFilter struct {
	Team, Actor, Action string
	From, To            time.Time
}

// List returns entries newest first with ID < beforeID (0 for the newest),
// at most limit (default 50).
func (r *AuditRepo) List(ctx context.Context, f AuditFilter, beforeID int64, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	return many[AuditEvent](ctx, r.db, `SELECT `+colsOf[AuditEvent]()+` FROM audit_events
		WHERE ($1 = '' OR team_id = $1) AND ($2 = '' OR actor_id = $2) AND ($3 = '' OR action = $3)
		AND ($4::timestamptz IS NULL OR at >= $4) AND ($5::timestamptz IS NULL OR at < $5)
		AND ($6::bigint = 0 OR id < $6::bigint) ORDER BY id DESC LIMIT $7`,
		f.Team, f.Actor, f.Action, nullTime(f.From), nullTime(f.To), beforeID, limit)
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// IDsByTeam lists the IDs of every environment of a team's projects.
func (r *EnvironmentRepo) IDsByTeam(ctx context.Context, teamID string) ([]string, error) {
	rows, err := r.db.Query(ctx, `SELECT e.id FROM environments e JOIN projects p ON p.id = e.project_id
		WHERE p.team_id = $1 ORDER BY e.id`, teamID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, mapErr(rows.Err())
}

// ListByTeamQueued lists a team's queued builds, oldest first.
func (r *BuildRepo) ListByTeamQueued(ctx context.Context, teamID string) ([]Build, error) {
	return many[Build](ctx, r.db, `SELECT `+prefixed("b", colsOf[Build]())+` FROM builds b JOIN projects p ON p.id = b.project_id
		WHERE p.team_id = $1 AND b.status = 'queued' ORDER BY b.created_at, b.id LIMIT 200`, teamID)
}
