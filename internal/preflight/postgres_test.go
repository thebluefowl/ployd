// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestPostgres(t *testing.T) {
	ping := func(v int, err error) func(context.Context, string) (int, error) {
		return func(_ context.Context, dsn string) (int, error) {
			if dsn != "postgres://x" {
				t.Errorf("dsn %q", dsn)
			}
			return v, err
		}
	}
	for _, tc := range []struct {
		name string
		c    Postgres
		want Status
		msg  string
	}{
		{"dev", Postgres{Mode: "dev"}, Skip, "(dev)"},
		{"cnpg", Postgres{Mode: "cnpg"}, Skip, "(cnpg)"},
		{"no dsn", Postgres{External: true}, Fail, "no DSN"},
		{"reachable", Postgres{External: true, DSN: "postgres://x", Ping: ping(160004, nil)}, Pass, "16.4"},
		{"too old", Postgres{External: true, DSN: "postgres://x", Ping: ping(150010, nil)}, Fail, "older than 16"},
		{"unreachable", Postgres{External: true, DSN: "postgres://x", Ping: ping(0, errors.New("connection refused"))}, Fail, "connection refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.c.Run(context.Background())
			if res.Status != tc.want || !strings.Contains(res.Message, tc.msg) {
				t.Fatalf("got %s %q", res.Status, res.Message)
			}
		})
	}
}

// Against a real server when one is configured (CI's Postgres jobs).
func TestPostgresReal(t *testing.T) {
	dsn := os.Getenv("PLOYD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("PLOYD_TEST_DATABASE_URL not set")
	}
	if res := (&Postgres{External: true, DSN: dsn}).Run(context.Background()); res.Status != Pass {
		t.Fatal(res)
	}
	if res := (&Postgres{External: true, DSN: "postgres://nobody@127.0.0.1:1/x?connect_timeout=2"}).Run(context.Background()); res.Status != Fail {
		t.Fatal(res)
	}
}
