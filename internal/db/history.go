// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"errors"
	"time"
)

// EventActor is who caused an event (contracts/events.schema.json actor).
type EventActor struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// EventTrigger is set on events caused by a workflow run.
type EventTrigger struct {
	WorkflowRunID string `json:"workflowRunId,omitempty"`
	Depth         int    `json:"depth,omitempty"`
}

// Event is a row of the events table: one contracts/events.schema.json
// event plus Seq, the insertion order (SSE Last-Event-ID and catch-up).
type Event struct {
	Seq           int64          `db:"seq"`
	ID            string         `db:"id"`
	Type          string         `db:"type"`
	OccurredAt    time.Time      `db:"occurred_at"`
	TeamID        string         `db:"team_id"`
	ProjectID     *string        `db:"project_id"`
	EnvironmentID *string        `db:"environment_id"`
	Actor         EventActor     `db:"actor"`
	Trigger       *EventTrigger  `db:"trigger"`
	Data          map[string]any `db:"data"`
}

// EventRepo stores events. Each insert is announced with
// NOTIFY ployd_events '<id>' when its transaction commits (Store.ListenEvents).
type EventRepo struct{ base }

// Insert stores e. An empty ID gets a new one and a zero OccurredAt is now.
// Validating Type and Data against the schema is the emitter's job.
func (r *EventRepo) Insert(ctx context.Context, e Event) (Event, error) {
	if e.Type == "" || e.TeamID == "" || e.Actor.Type == "" {
		return Event{}, errors.New("db: event needs type, team and actor type")
	}
	if e.OccurredAt.IsZero() {
		e.OccurredAt = time.Now()
	}
	return one[Event](ctx, r.db, insertSQL("events", []string{"id", "type", "occurred_at", "team_id", "project_id",
		"environment_id", "actor", "trigger", "data"}, colsOf[Event]()),
		idOr(e.ID, PrefixEvent), e.Type, e.OccurredAt, e.TeamID, e.ProjectID, e.EnvironmentID, e.Actor, e.Trigger,
		emptyIfNil(e.Data))
}

// Get returns the event with id.
func (r *EventRepo) Get(ctx context.Context, id string) (Event, error) {
	return one[Event](ctx, r.db, `SELECT `+colsOf[Event]()+` FROM events WHERE id = $1`, id)
}

// ListAfter returns a team's events with Seq > afterSeq, oldest first, at
// most limit (default 100).
func (r *EventRepo) ListAfter(ctx context.Context, teamID string, afterSeq int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return many[Event](ctx, r.db, `SELECT `+colsOf[Event]()+` FROM events WHERE team_id = $1 AND seq > $2
		ORDER BY seq LIMIT $3`, teamID, afterSeq, limit)
}

// AuditEvent is a row of the append-only audit log.
type AuditEvent struct {
	ID         int64          `db:"id"`
	At         time.Time      `db:"at"`
	ActorType  string         `db:"actor_type"`
	ActorID    *string        `db:"actor_id"`
	TeamID     *string        `db:"team_id"`
	Action     string         `db:"action"`
	TargetType string         `db:"target_type"`
	TargetID   string         `db:"target_id"`
	Details    map[string]any `db:"details"`
}

// AuditRepo appends to and reads the audit log. The table refuses UPDATE,
// DELETE and TRUNCATE.
type AuditRepo struct{ base }

// Append adds an entry (a zero At is now).
func (r *AuditRepo) Append(ctx context.Context, a AuditEvent) (AuditEvent, error) {
	if a.At.IsZero() {
		a.At = time.Now()
	}
	return one[AuditEvent](ctx, r.db, insertSQL("audit_events", []string{"at", "actor_type", "actor_id", "team_id",
		"action", "target_type", "target_id", "details"}, colsOf[AuditEvent]()),
		a.At, a.ActorType, a.ActorID, a.TeamID, a.Action, a.TargetType, a.TargetID, emptyIfNil(a.Details))
}

// ListByTeam returns a team's entries newest first, with ID < beforeID
// (0 for the newest), at most limit (default 50).
func (r *AuditRepo) ListByTeam(ctx context.Context, teamID string, beforeID int64, limit int) ([]AuditEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	return many[AuditEvent](ctx, r.db, `SELECT `+colsOf[AuditEvent]()+` FROM audit_events
		WHERE team_id = $1 AND ($2 = 0 OR id < $2) ORDER BY id DESC LIMIT $3`, teamID, beforeID, limit)
}

// OutboxEntry asks the reconciler to project object ObjectID of Kind
// (e.g. "project", "environment", "release") into its CRs.
type OutboxEntry struct {
	ID       int64  `db:"id"`
	Kind     string `db:"kind"`
	ObjectID string `db:"object_id"`
	// Payload is extra data for the consumer; the `team` kind carries
	// {id, slug, deleted} (WP-18), the others none.
	Payload     map[string]any `db:"payload"`
	CreatedAt   time.Time      `db:"created_at"`
	ProcessedAt *time.Time     `db:"processed_at"`
}

// OutboxRepo writes and drains the outbox.
type OutboxRepo struct{ base }

// Enqueue adds an entry. Call it on the Repos of the transaction that wrote
// the object (Store.WithTx), so both commit or neither does.
func (r *OutboxRepo) Enqueue(ctx context.Context, kind, objectID string) (OutboxEntry, error) {
	return one[OutboxEntry](ctx, r.db, `INSERT INTO outbox (kind, object_id) VALUES ($1, $2) RETURNING `+colsOf[OutboxEntry](),
		kind, objectID)
}

// EnqueuePayload adds an entry with a payload (see OutboxEntry.Payload).
func (r *OutboxRepo) EnqueuePayload(ctx context.Context, kind, objectID string, payload map[string]any) (OutboxEntry, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	return one[OutboxEntry](ctx, r.db, `INSERT INTO outbox (kind, object_id, payload) VALUES ($1, $2, $3) RETURNING `+
		colsOf[OutboxEntry](), kind, objectID, payload)
}

// Claim locks up to limit unprocessed entries, oldest first, skipping ones
// another reconciler holds. Call it inside WithTx and MarkProcessed in the
// same transaction.
func (r *OutboxRepo) Claim(ctx context.Context, limit int) ([]OutboxEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	return many[OutboxEntry](ctx, r.db, `SELECT `+colsOf[OutboxEntry]()+` FROM outbox WHERE processed_at IS NULL
		ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
}

// MarkProcessed marks entries done.
func (r *OutboxRepo) MarkProcessed(ctx context.Context, ids ...int64) error {
	_, err := r.db.Exec(ctx, `UPDATE outbox SET processed_at = now() WHERE id = ANY($1) AND processed_at IS NULL`, ids)
	return mapErr(err)
}

// DeleteProcessedBefore removes processed entries older than t.
func (r *OutboxRepo) DeleteProcessedBefore(ctx context.Context, t time.Time) (int64, error) {
	tag, err := r.db.Exec(ctx, `DELETE FROM outbox WHERE processed_at IS NOT NULL AND processed_at < $1`, t)
	return tag.RowsAffected(), mapErr(err)
}
