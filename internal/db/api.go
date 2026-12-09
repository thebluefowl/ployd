// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

// Queries ployd-api (WP-03) needs beyond the WP-02 repositories. They are
// reached from a Repos (pool or transaction) through methods, so Repos
// itself is unchanged.

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Session is a signed-in dashboard session. Hash is the SHA-256 of the
// secret in the ployd_session cookie.
type Session struct {
	Hash       []byte    `db:"hash"`
	UserID     string    `db:"user_id"`
	CreatedAt  time.Time `db:"created_at"`
	LastSeenAt time.Time `db:"last_seen_at"`
	ExpiresAt  time.Time `db:"expires_at"`
}

// SessionRepo stores sessions.
type SessionRepo struct{ base }

// Sessions returns the session repository bound to the same pool or
// transaction as r.
func (r *Repos) Sessions() *SessionRepo { return &SessionRepo{r.Users.base} }

// Create stores a session.
func (r *SessionRepo) Create(ctx context.Context, s Session) (Session, error) {
	return one[Session](ctx, r.db, insertSQL("sessions", []string{"hash", "user_id", "expires_at"}, colsOf[Session]()),
		s.Hash, s.UserID, s.ExpiresAt)
}

// GetValid returns the unexpired session whose secret hashes to hash.
func (r *SessionRepo) GetValid(ctx context.Context, hash []byte, now time.Time) (Session, error) {
	return one[Session](ctx, r.db, `SELECT `+colsOf[Session]()+` FROM sessions WHERE hash = $1 AND expires_at > $2`, hash, now)
}

// Touch records use of a session and moves its expiry (sliding expiry).
func (r *SessionRepo) Touch(ctx context.Context, hash []byte, now, expires time.Time) error {
	return execOne(ctx, r.db, `UPDATE sessions SET last_seen_at = $2, expires_at = $3 WHERE hash = $1`, hash, now, expires)
}

// Delete ends a session. A missing session is not an error.
func (r *SessionRepo) Delete(ctx context.Context, hash []byte) error {
	_, err := r.db.Exec(ctx, `DELETE FROM sessions WHERE hash = $1`, hash)
	return mapErr(err)
}

// DeleteExpired removes sessions that expired before now.
func (r *SessionRepo) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	tag, err := r.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, now)
	return tag.RowsAffected(), mapErr(err)
}

// GithubDeliveryRepo remembers handled GitHub webhook deliveries.
type GithubDeliveryRepo struct{ base }

// GithubDeliveries returns the deliveries repository bound to r's pool or
// transaction.
func (r *Repos) GithubDeliveries() *GithubDeliveryRepo { return &GithubDeliveryRepo{r.Users.base} }

// Record notes delivery id and reports whether it was new. Call it in the
// transaction that acts on the delivery, so a retry is a no-op.
func (r *GithubDeliveryRepo) Record(ctx context.Context, id, event string) (bool, error) {
	tag, err := r.db.Exec(ctx, `INSERT INTO github_deliveries (id, event) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, id, event)
	if err != nil {
		return false, mapErr(err)
	}
	return tag.RowsAffected() == 1, nil
}

// BuildFilter narrows a project's build list. Empty fields match all.
type BuildFilter struct {
	Status string
	Branch string
}

// ListByProjectFiltered is ListByProject with a status and branch filter.
func (r *BuildRepo) ListByProjectFiltered(ctx context.Context, projectID string, f BuildFilter, p Page) ([]Build, string, error) {
	l := p.limit()
	items, err := many[Build](ctx, r.db, `SELECT `+colsOf[Build]()+` FROM builds
		WHERE project_id = $1 AND ($2 = '' OR id < $2) AND ($3 = '' OR status = $3) AND ($4 = '' OR branch = $4)
		ORDER BY id DESC LIMIT $5`, projectID, p.After, f.Status, f.Branch, l)
	return items, next(items, l, func(v Build) string { return v.ID }), err
}

// ErrNotCancellable is returned by Cancel for a build that already ended.
var ErrNotCancellable = errors.New("db: build is not cancellable")

// Cancel marks a build that has not ended cancelled. It returns
// ErrNotCancellable when the build already ended and ErrNotFound when it
// does not exist. The builder sees the status and stops the pod.
func (r *BuildRepo) Cancel(ctx context.Context, id string, at time.Time) (Build, error) {
	b, err := one[Build](ctx, r.db, `UPDATE builds SET status = 'cancelled', finished_at = $2
		WHERE id = $1 AND status IN ('awaiting_approval', 'queued', 'running') RETURNING `+colsOf[Build](), id, at)
	if errors.Is(err, ErrNotFound) {
		if _, gerr := r.Get(ctx, id); gerr != nil {
			return Build{}, gerr
		}
		return Build{}, ErrNotCancellable
	}
	return b, err
}

// GetForUpdate returns the environment with id, locked until the
// transaction ends (rollback and deploy serialise on it).
func (r *EnvironmentRepo) GetForUpdate(ctx context.Context, id string) (Environment, error) {
	return one[Environment](ctx, r.db, `SELECT `+colsOf[Environment]()+` FROM environments WHERE id = $1 FOR UPDATE`, id)
}

// ManifestReleaseID is the release whose artifact (SPA manifest
// manifests/<id>.json, or image) a release serves: a rollback or promote
// reuses an earlier release's artifact, recorded in RolledBackFrom, which
// always names the release that built it (never another rollback).
func (rel Release) ManifestReleaseID() string {
	if rel.RolledBackFrom != nil && *rel.RolledBackFrom != "" {
		return *rel.RolledBackFrom
	}
	return rel.ID
}

// EventFilter narrows an event list. The events visible are those of a
// team in TeamIDs or a project in ProjectIDs (a membership limited to some
// projects); ProjectID and Type narrow further. Type ending in "." matches
// a prefix ("build.").
type EventFilter struct {
	TeamIDs    []string
	ProjectIDs []string
	ProjectID  string
	Type       string
}

// List returns a page of events newest first. The cursor is an event id.
func (r *EventRepo) List(ctx context.Context, f EventFilter, p Page) ([]Event, string, error) {
	l := p.limit()
	typeExact, typePrefix := f.Type, ""
	if strings.HasSuffix(f.Type, ".") {
		typeExact, typePrefix = "", f.Type
	}
	if f.TeamIDs == nil {
		f.TeamIDs = []string{}
	}
	if f.ProjectIDs == nil {
		f.ProjectIDs = []string{}
	}
	items, err := many[Event](ctx, r.db, `SELECT `+colsOf[Event]()+` FROM events
		WHERE (team_id = ANY($1) OR project_id = ANY($2)) AND ($3 = '' OR project_id = $3)
		AND ($4 = '' OR type = $4) AND ($5 = '' OR starts_with(type, $5)) AND ($6 = '' OR id < $6)
		ORDER BY id DESC LIMIT $7`, f.TeamIDs, f.ProjectIDs, f.ProjectID, typeExact, typePrefix, p.After, l)
	return items, next(items, l, func(v Event) string { return v.ID }), err
}
