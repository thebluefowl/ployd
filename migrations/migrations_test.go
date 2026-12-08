// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package migrations_test

import (
	"context"
	"testing"

	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/migrations"
)

// TestUpDownUp applies every migration, rolls all of them back, checks
// nothing is left, and applies them again.
func TestUpDownUp(t *testing.T) {
	ctx := context.Background()
	url := dbtest.NewDatabase(t)
	db, err := migrations.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	p, err := migrations.Provider(db)
	if err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename <> 'goose_db_version'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	res, err := p.Up(ctx)
	if err != nil {
		t.Fatalf("up: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("no migrations applied")
	}
	tables := count()
	if tables < 25 {
		t.Fatalf("only %d tables after up", tables)
	}
	if _, err := p.DownTo(ctx, 0); err != nil {
		t.Fatalf("down: %v", err)
	}
	if n := count(); n != 0 {
		t.Fatalf("%d tables left after down", n)
	}
	var fns int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'public'`).Scan(&fns); err != nil {
		t.Fatal(err)
	}
	if fns != 0 {
		t.Fatalf("%d functions left after down", fns)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if n := count(); n != tables {
		t.Fatalf("second up made %d tables, first %d", n, tables)
	}
	// Each step down and up again on its own.
	for range res {
		if _, err := p.Down(ctx); err != nil {
			t.Fatalf("step down: %v", err)
		}
	}
	for range res {
		if _, err := p.UpByOne(ctx); err != nil {
			t.Fatalf("step up: %v", err)
		}
	}
}
