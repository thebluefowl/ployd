// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver

import (
	"context"

	"github.com/thebluefowl/ployd/internal/db"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/previews"
)

// Wake handles an edge replica's Wake for a server-app preview with the
// default preview settings (cap 10, sleep_lru). See WakeWith.
func Wake(ctx context.Context, store *db.Store, envID string) (*edgev1.WakeResult, error) {
	return WakeWith(ctx, store, envID, previews.DefaultSettings())
}

// WakeWith handles an edge replica's Wake under the preview cap (WP-12,
// internal/previews): a sleeping preview is flipped awake in Postgres
// (asleep = false, state waking, woken_at) with an outbox row in the same
// transaction when the cap has room, or when sleep_lru can put an idle
// preview to sleep to make room; otherwise it is queued. The operator
// scales it from 0 to 1 and, once a pod is ready, marks it running and
// writes preview.woken. The result: WAKING (asked now, or already
// waking), RUNNING (nothing to do), QUEUED (the cap is full) or FAILED
// (unknown, deleted or failed environment).
func WakeWith(ctx context.Context, store *db.Store, envID string, set previews.Settings) (*edgev1.WakeResult, error) {
	r, err := previews.Wake(ctx, store, envID, set)
	if err != nil {
		return nil, err
	}
	res := &edgev1.WakeResult{EnvironmentId: envID, Message: r.Message}
	switch r.Outcome {
	case previews.Running:
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_RUNNING
	case previews.Waking:
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_WAKING
	case previews.Queued:
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_QUEUED
	default:
		res.Outcome = edgev1.WakeOutcome_WAKE_OUTCOME_FAILED
	}
	return res, nil
}
