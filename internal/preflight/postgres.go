// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Postgres checks that an external Postgres answers and is version 16 or
// later. The dev and CloudNativePG databases are made by the install
// itself, so the check is skipped for them.
type Postgres struct {
	External bool
	// Mode is shown when skipped (dev, cnpg).
	Mode string
	DSN  string
	// Ping returns the server_version_num; default connects with pgx.
	Ping func(ctx context.Context, dsn string) (int, error)
}

func (*Postgres) Name() string  { return "postgres" }
func (*Postgres) Title() string { return "Postgres" }

// MinPostgres is the oldest supported server_version_num (16.0).
const MinPostgres = 160000

func (c *Postgres) Run(ctx context.Context) Result {
	if !c.External {
		mode := c.Mode
		if mode == "" {
			mode = "dev"
		}
		return skip("the install runs its own Postgres (" + mode + ")")
	}
	if c.DSN == "" {
		return fail("no DSN for the external Postgres (postgres.external.existingSecret, postgres.existingSecret or postgres.url)")
	}
	ping := c.Ping
	if ping == nil {
		ping = pgxPing
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	v, err := ping(ctx, c.DSN)
	if err != nil {
		return fail("cannot connect to the external Postgres: " + err.Error())
	}
	ver := fmt.Sprintf("%d.%d", v/10000, v%10000)
	if v < MinPostgres {
		return fail(fmt.Sprintf("Postgres %s is older than 16", ver))
	}
	return pass("connected, Postgres " + ver)
}

func pgxPing(ctx context.Context, dsn string) (int, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var s string
	if err := conn.QueryRow(ctx, "SHOW server_version_num").Scan(&s); err != nil {
		return 0, err
	}
	return strconv.Atoi(s)
}
