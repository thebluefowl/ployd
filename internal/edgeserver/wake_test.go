// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver_test

import (
	"context"
	"testing"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/edgeserver"
)

// Wake on a sleeping preview flips it awake in Postgres with an outbox row
// (the operator scales it up); asking again, or for a running or unknown
// environment, writes nothing.
func TestWakeFlipsSleepingPreview(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	branch := "feat"
	prev, err := f.store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "preview",
		RefBranch: &branch, Hostname: "web-feat.apps.test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Pool.Exec(ctx, `UPDATE environments SET asleep = true, state = 'sleeping' WHERE id = $1`, prev.ID); err != nil {
		t.Fatal(err)
	}
	outbox := func() (n int) {
		if err := f.store.Pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE kind = 'environment' AND object_id = $1`,
			prev.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	res, err := edgeserver.Wake(ctx, f.store, prev.ID)
	if err != nil || res.GetOutcome() != edgev1.WakeOutcome_WAKE_OUTCOME_WAKING || res.GetEnvironmentId() != prev.ID {
		t.Fatalf("wake: %v %v", res, err)
	}
	var asleep bool
	var state string
	var woken bool
	if err := f.store.Pool.QueryRow(ctx, `SELECT asleep, state, woken_at IS NOT NULL FROM environments WHERE id = $1`,
		prev.ID).Scan(&asleep, &state, &woken); err != nil {
		t.Fatal(err)
	}
	if asleep || state != "waking" || !woken || outbox() != 1 {
		t.Fatalf("asleep=%v state=%s outbox=%d", asleep, state, outbox())
	}
	// Again while waking: still WAKING, no second outbox row.
	if res, _ := edgeserver.Wake(ctx, f.store, prev.ID); res.GetOutcome() != edgev1.WakeOutcome_WAKE_OUTCOME_WAKING || outbox() != 1 {
		t.Fatalf("second wake: %v outbox=%d", res, outbox())
	}
	if _, err := f.store.Pool.Exec(ctx, `UPDATE environments SET state = 'running' WHERE id = $1`, prev.ID); err != nil {
		t.Fatal(err)
	}
	if res, _ := edgeserver.Wake(ctx, f.store, prev.ID); res.GetOutcome() != edgev1.WakeOutcome_WAKE_OUTCOME_RUNNING {
		t.Fatalf("running: %v", res)
	}
	if res, _ := edgeserver.Wake(ctx, f.store, "env_01jf3vc12b4c6d8e0f2g4h6j8z"); res.GetOutcome() != edgev1.WakeOutcome_WAKE_OUTCOME_FAILED {
		t.Fatalf("unknown: %v", res)
	}
}
