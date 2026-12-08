// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package migrations holds Ployd's Postgres schema as goose v3 SQL
// migrations, embedded in the binary, and runs them.
package migrations

import (
	"context"
	"database/sql"
	"embed"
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
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	return nil
}
