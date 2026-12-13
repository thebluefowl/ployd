// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver_test

import (
	"context"
	"testing"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/edgeserver"
	"github.com/thebluefowl/ployd/internal/previews"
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

// The cap decides the Wake RPC (WP-12): with the cap full and nothing idle
// to evict, a sleeping server-app preview is QUEUED; the snapshot carries
// the preview access keys.
func TestWakeUnderCapAndAccessKeys(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	mk := func(name string, asleep bool) db.Environment {
		branch := name
		e, err := f.store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "preview",
			RefBranch: &branch, Hostname: "web-" + name + ".apps.test"})
		if err != nil {
			t.Fatal(err)
		}
		rel, err := f.store.Releases.Create(ctx, db.Release{EnvironmentID: e.ID, Source: "deploy", Workload: "node-server"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Pool.Exec(ctx, `UPDATE environments SET current_release_id = $2, asleep = $3,
			state = CASE WHEN $3 THEN 'sleeping' ELSE 'running' END, open_connections = 1 WHERE id = $1`, e.ID, rel.ID, asleep); err != nil {
			t.Fatal(err)
		}
		return e
	}
	mk("a", false)
	b := mk("b", true)
	res, err := edgeserver.WakeWith(ctx, f.store, b.ID, previews.Settings{Max: 1, WhenFull: previews.WhenFullSleepLRU})
	if err != nil || res.GetOutcome() != edgev1.WakeOutcome_WAKE_OUTCOME_QUEUED {
		t.Fatalf("wake beyond the cap: %v %v", res, err)
	}
	if res, _ := edgeserver.WakeWith(ctx, f.store, b.ID, previews.Settings{Max: 2}); res.GetOutcome() != edgev1.WakeOutcome_WAKE_OUTCOME_WAKING {
		t.Fatalf("wake with room: %v", res)
	}
	key := &edgev1.AccessKey{KeyId: "pk1", PublicKey: make([]byte, 32)}
	srv := edgeserver.New(edgeserver.Config{Store: f.store, Token: "t", AccessKeys: []*edgev1.AccessKey{key}})
	if ks := srv.Snapshot().GetAccessKeys(); len(ks) != 1 || ks[0].GetKeyId() != "pk1" {
		t.Fatalf("snapshot keys: %v", ks)
	}
}
