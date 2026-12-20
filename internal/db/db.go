// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package db is Ployd's data access layer over Postgres (pgx v5). Postgres
// is the source of truth for people, history and settings; CRDs hold only
// the desired runtime state, keyed by the same IDs.
//
// A Store holds a pool and a set of repositories, one per entity
// (Store.Users, Store.Projects, ...). WithTx runs a function with the same
// repositories bound to one transaction, which is how the API writes a row
// and its outbox entry atomically:
//
//	err := store.WithTx(ctx, func(r *db.Repos) error {
//	    p, err := r.Projects.Create(ctx, p)
//	    if err != nil { return err }
//	    return r.Outbox.Enqueue(ctx, "project", p.ID)
//	})
//
// Secret columns (env var values, database URLs, the OIDC client secret) are
// sealed with internal/crypto/envelope before they reach Postgres.
//
// Permission logic is not here: roles store their permission names as data
// and internal/authz decides what they mean.
package db

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thebluefowl/ployd/internal/crypto/envelope"
)

var (
	// ErrNotFound means no row matched.
	ErrNotFound = errors.New("db: not found")
	// ErrConflict means a unique constraint refused the write (e.g. a slug,
	// hostname or env var key already taken).
	ErrConflict = errors.New("db: conflict")
	// ErrReferenced means a foreign key refused the write: the row is still
	// in use (deleting a role members hold) or points at a missing row.
	ErrReferenced = errors.New("db: foreign key violation")
	// ErrInvalid means a CHECK or NOT NULL constraint refused a value.
	ErrInvalid = errors.New("db: invalid value")
	// ErrNoKeys means a secret column was used without an Envelope.
	ErrNoKeys = errors.New("db: no encryption keys configured")
)

// DBTX is what repositories run queries on: a pool, a connection or a
// transaction.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Repos is the set of repositories, bound to a pool or to one transaction.
type Repos struct {
	Users         *UserRepo
	Teams         *TeamRepo
	Roles         *RoleRepo
	Memberships   *MembershipRepo
	Tokens        *TokenRepo
	Settings      *SettingsRepo
	Projects      *ProjectRepo
	Environments  *EnvironmentRepo
	Builds        *BuildRepo
	Releases      *ReleaseRepo
	EnvVars       *EnvVarRepo
	Domains       *DomainRepo
	DeployHooks   *DeployHookRepo
	ShareLinks    *ShareLinkRepo
	Jobs          *JobRepo
	JobRuns       *JobRunRepo
	DBConnections *DBConnectionRepo
	Workflows     *WorkflowRepo
	Alerts        *AlertRepo
	Events        *EventRepo
	Audit         *AuditRepo
	UsageWarnings *UsageWarningRepo
	Outbox        *OutboxRepo
}

// DB is what the repositories run on (the pool, or the transaction inside
// WithTx), for packages that write their own SQL in the same transaction.
func (r *Repos) DB() DBTX { return r.Users.db }

type base struct {
	db  DBTX
	env *envelope.Envelope
}

func newRepos(db DBTX, env *envelope.Envelope) *Repos {
	b := base{db: db, env: env}
	return &Repos{
		Users: &UserRepo{b}, Teams: &TeamRepo{b}, Roles: &RoleRepo{b},
		Memberships: &MembershipRepo{b}, Tokens: &TokenRepo{b}, Settings: &SettingsRepo{b},
		Projects: &ProjectRepo{b}, Environments: &EnvironmentRepo{b}, Builds: &BuildRepo{b},
		Releases: &ReleaseRepo{b}, EnvVars: &EnvVarRepo{b}, Domains: &DomainRepo{b},
		DeployHooks: &DeployHookRepo{b}, ShareLinks: &ShareLinkRepo{b}, Jobs: &JobRepo{b},
		JobRuns: &JobRunRepo{b}, DBConnections: &DBConnectionRepo{b}, Workflows: &WorkflowRepo{b},
		Alerts: &AlertRepo{b}, Events: &EventRepo{b}, Audit: &AuditRepo{b}, UsageWarnings: &UsageWarningRepo{b}, Outbox: &OutboxRepo{b},
	}
}

// Store is the entry point: repositories over a pool, plus transactions.
type Store struct {
	*Repos
	Pool *pgxpool.Pool
	env  *envelope.Envelope
}

// New returns a Store over pool. env seals secret columns; it may be nil
// when the caller never touches them (secret operations then fail with
// ErrNoKeys).
func New(pool *pgxpool.Pool, env *envelope.Envelope) *Store {
	return &Store{Repos: newRepos(pool, env), Pool: pool, env: env}
}

// DefaultMaxConns is a pool's size when the URL does not set
// pool_max_conns.
const DefaultMaxConns = 16

// Open connects a pool to url and returns a Store. It does not migrate; run
// migrations.Up first.
func Open(ctx context.Context, url string, env *envelope.Envelope) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("db: connect: %w", err)
	}
	// pgxpool's default is max(4, CPUs). A Ployd process keeps some
	// connections for good (LISTEN for events and job changes, River's
	// leader and notifier), so four left a busy ployd-api with none for
	// requests (wave 6, CI). The URL's pool_max_conns still wins.
	if !strings.Contains(url, "pool_max_conns") && cfg.MaxConns < DefaultMaxConns {
		cfg.MaxConns = DefaultMaxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("db: connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: ping: %w", err)
	}
	return New(pool, env), nil
}

// Close closes the pool.
func (s *Store) Close() { s.Pool.Close() }

// WithTx runs fn with repositories bound to one transaction, committed when
// fn returns nil and rolled back otherwise.
func (s *Store) WithTx(ctx context.Context, fn func(r *Repos) error) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		return fn(newRepos(tx, s.env))
	})
}

// WithPgxTx is WithTx for callers that also need the transaction itself
// (River's InsertTx).
func (s *Store) WithPgxTx(ctx context.Context, fn func(tx pgx.Tx, r *Repos) error) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		return fn(tx, newRepos(tx, s.env))
	})
}

// EventsChannel is the NOTIFY channel an inserted event is announced on;
// the payload is the event id.
const EventsChannel = "ployd_events"

// ListenEvents holds a connection listening on EventsChannel and calls fn
// with each new event id until ctx ends or fn returns an error. Delivery is
// at most once per listener; consumers catch up with Events.ListAfter.
func (s *Store) ListenEvents(ctx context.Context, ready func(), fn func(id string) error) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+EventsChannel); err != nil {
		return err
	}
	defer func() {
		// Leave the pooled connection clean.
		_, _ = conn.Exec(context.WithoutCancel(ctx), "UNLISTEN "+EventsChannel)
	}()
	if ready != nil {
		ready()
	}
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if err := fn(n.Payload); err != nil {
			return err
		}
	}
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return fmt.Errorf("%w: %s", ErrConflict, pg.ConstraintName)
		case "23503":
			return fmt.Errorf("%w: %s", ErrReferenced, pg.ConstraintName)
		case "23514", "23502", "22P02", "22003":
			return fmt.Errorf("%w: %s", ErrInvalid, firstNonEmpty(pg.ConstraintName, pg.ColumnName, pg.Message))
		}
	}
	return err
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// one runs a query that returns exactly one row, scanned into T by column
// name.
func one[T any](ctx context.Context, db DBTX, sql string, args ...any) (T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		var zero T
		return zero, mapErr(err)
	}
	v, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[T])
	return v, mapErr(err)
}

// many runs a query and scans every row into T by column name.
func many[T any](ctx context.Context, db DBTX, sql string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	v, err := pgx.CollectRows(rows, pgx.RowToStructByName[T])
	return v, mapErr(err)
}

// execOne runs a statement that must touch exactly one row.
func execOne(ctx context.Context, db DBTX, sql string, args ...any) error {
	tag, err := db.Exec(ctx, sql, args...)
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// insert builds INSERT INTO table (cols) VALUES ($1...) RETURNING returning.
func insertSQL(table string, cols []string, returning string) string {
	ph := make([]string, len(cols))
	for i := range cols {
		ph[i] = fmt.Sprintf("$%d", i+1)
	}
	return "INSERT INTO " + table + " (" + strings.Join(cols, ", ") + ") VALUES (" +
		strings.Join(ph, ", ") + ") RETURNING " + returning
}

// Page asks for one page of a list ordered newest first. After is the
// previous page's NextCursor; Limit defaults to 50 and is capped at 200.
type Page struct {
	After string
	Limit int
}

func (p Page) limit() int {
	switch {
	case p.Limit <= 0:
		return 50
	case p.Limit > 200:
		return 200
	}
	return p.Limit
}

// next is the cursor for the page after items: the last id when the page is
// full, else "" (the last page).
func next[T any](items []T, limit int, id func(T) string) string {
	if len(items) < limit || len(items) == 0 {
		return ""
	}
	return id(items[len(items)-1])
}
