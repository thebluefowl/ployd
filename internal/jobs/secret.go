// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/thebluefowl/ployd/internal/db"
)

// CronSecretKey is the env var HTTP jobs send as the bearer token, as
// Vercel does.
const CronSecretKey = "CRON_SECRET"

// CronSecret returns the project's production CRON_SECRET (a runtime env
// var, decrypted). When there is none it generates one, stores it as a
// runtime production variable and queues the production environment for
// the operator, so the app's pods get the same value; created reports
// that.
func CronSecret(ctx context.Context, store *db.Store, projectID string) (secret string, created bool, err error) {
	if v, ok, err := findCronSecret(ctx, store.Repos, projectID); err != nil || ok {
		return v, false, err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", false, err
	}
	secret = hex.EncodeToString(b)
	err = store.WithTx(ctx, func(r *db.Repos) error {
		if _, err := r.EnvVars.Create(ctx, db.EnvVar{ProjectID: projectID, Key: CronSecretKey, Kind: "runtime",
			Scope: "production", Value: secret}); err != nil {
			return err
		}
		if _, err := r.Audit.Append(ctx, db.AuditEvent{ActorType: "system", ActorID: ptr("ployd-jobs"),
			TeamID: teamOf(ctx, r, projectID), Action: "env_var.create", TargetType: "env_var",
			Details: map[string]any{"key": CronSecretKey, "scope": "production", "kind": "runtime",
				"reason": "generated for HTTP jobs"}}); err != nil {
			return err
		}
		env, err := r.Environments.GetProduction(ctx, projectID)
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = r.Outbox.Enqueue(ctx, "environment", env.ID)
		return err
	})
	if errors.Is(err, db.ErrConflict) {
		// Another replica (or a person) set it first: use theirs.
		v, ok, err := findCronSecret(ctx, store.Repos, projectID)
		if err == nil && !ok {
			err = errors.New("CRON_SECRET exists but is not a runtime variable")
		}
		return v, false, err
	}
	if err != nil {
		return "", false, err
	}
	return secret, true, nil
}

func findCronSecret(ctx context.Context, r *db.Repos, projectID string) (string, bool, error) {
	vars, err := r.EnvVars.ListWithValues(ctx, projectID)
	if err != nil {
		return "", false, err
	}
	for _, v := range vars {
		if v.Key != CronSecretKey || v.Scope != "production" {
			continue
		}
		if v.Kind == "build" {
			return "", false, fmt.Errorf("%s is set as a build-only variable; make it a runtime variable so the app can check it", CronSecretKey)
		}
		return v.Value, true, nil
	}
	return "", false, nil
}

func teamOf(ctx context.Context, r *db.Repos, projectID string) *string {
	p, err := r.Projects.Get(ctx, projectID)
	if err != nil {
		return nil
	}
	return &p.TeamID
}

func ptr[T any](v T) *T { return &v }
