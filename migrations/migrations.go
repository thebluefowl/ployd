// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package migrations holds Ployd's Postgres schema as goose v3 SQL
// migrations, embedded in the binary, and runs them.
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/pressly/goose/v3"
)

// FS holds the migration files.
//
//go:embed *.sql
var FS embed.FS

// Provider returns a goose provider for db over the embedded migrations.
func Provider(db *sql.DB) (*goose.Provider, error) {
	return goose.NewProvider(goose.DialectPostgres, db, FS)
}

// Open opens a database/sql handle on url with the pgx driver, for goose.
func Open(url string) (*sql.DB, error) {
	return sql.Open("pgx", url)
}

// ErrDatabaseNewer means the database is at a schema version this binary
// does not know: migrations only go forward, so a downgrade is refused.
var ErrDatabaseNewer = errors.New("database schema is newer than this release; downgrades are not supported")

// CheckNotNewer fails with ErrDatabaseNewer when the database's version is
// above the newest embedded migration.
func CheckNotNewer(ctx context.Context, p *goose.Provider) error {
	cur, err := p.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	return checkVersions(cur, p.ListSources())
}

func checkVersions(cur int64, sources []*goose.Source) error {
	var latest int64
	for _, s := range sources {
		latest = max(latest, s.Version)
	}
	if cur > latest {
		return fmt.Errorf("%w (database at %d, newest known %d)", ErrDatabaseNewer, cur, latest)
	}
	return nil
}

// Up applies every pending migration to the database at url.
func Up(ctx context.Context, url string) error {
	db, err := Open(url)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	p, err := Provider(db)
	if err != nil {
		return err
	}
	if err := CheckNotNewer(ctx, p); err != nil {
		return err
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	return nil
}
