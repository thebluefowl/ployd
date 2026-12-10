// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
)

// Wake handles an edge replica's Wake for a server-app preview (WP-13,
// minimal: the cap, queueing and the idle timer are WP-12). A sleeping
// environment is flipped awake in Postgres (asleep = false, state waking,
// woken_at) with an outbox row in the same transaction; the operator then
// scales its Deployment from 0 to 1 and, once a pod is ready, marks it
// running and writes preview.woken. The result says where it stands:
// WAKING (asked now, or already waking), RUNNING (nothing to do) or
// FAILED (unknown, deleted or failed environment).
func Wake(ctx context.Context, store *db.Store, envID string) (*edgev1.WakeResult, error) {
	res := &edgev1.WakeResult{EnvironmentId: envID}
	var state string
	err := pgx.BeginFunc(ctx, store.Pool, func(tx pgx.Tx) error {
		var asleep bool
		err := tx.QueryRow(ctx, `SELECT state, asleep FROM environments WHERE id = $1 FOR UPDATE`, envID).Scan(&state, &asleep)
		if errors.Is(err, pgx.ErrNoRows) {
			state = "unknown"
			return nil
		}
		if err != nil {
			return err
		}
		if !asleep || state == "deleted" {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE environments SET asleep = false, state = 'waking', woken_at = now(),
			updated_at = now() WHERE id = $1`, envID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO outbox (kind, object_id) VALUES ('environment', $1)`, envID); err != nil {
			return fmt.Errorf("outbox: %w", err)
		}
		state = "waking"
		return nil
	})
	if err != nil {
		return nil, err
	}
	switch state {
	case "waking":
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_WAKING
	case "running":
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_RUNNING
	case "queued":
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_QUEUED
	case "building", "sleeping":
		// Not asleep in Postgres but no pods yet: the operator is on it.
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_WAKING
	default:
		res.Outcome, res.Message = edgev1.WakeOutcome_WAKE_OUTCOME_FAILED, "environment is "+state
	}
	return res, nil
}
