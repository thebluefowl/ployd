// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

// WP-17: what the DNS checker and the domain endpoints need beyond the
// DomainRepo basics in projects.go.

// ListAll lists every domain, least recently checked first (the DNS
// checker's walk).
func (r *DomainRepo) ListAll(ctx context.Context) ([]Domain, error) {
	return many[Domain](ctx, r.db, `SELECT `+colsOf[Domain]()+` FROM domains ORDER BY last_checked_at NULLS FIRST, id`)
}

// GetForUpdate returns the domain with id, locked until the transaction
// ends.
func (r *DomainRepo) GetForUpdate(ctx context.Context, id string) (Domain, error) {
	return one[Domain](ctx, r.db, `SELECT `+colsOf[Domain]()+` FROM domains WHERE id = $1 FOR UPDATE`, id)
}

// SetVerification records a DNS check: the verification state, why it is
// not verified (nil when it is) and when it ran. Leaving "verified" also
// puts the certificate back to pending, so a domain that comes back goes
// through the certificate step again before it is attached.
func (r *DomainRepo) SetVerification(ctx context.Context, id, state string, message *string, at time.Time) (Domain, error) {
	return one[Domain](ctx, r.db, `UPDATE domains SET verification_state = $2, message = $3, last_checked_at = $4,
		tls_state = CASE WHEN $2 = 'verified' THEN tls_state ELSE 'pending' END
		WHERE id = $1 RETURNING `+colsOf[Domain](), id, state, message, at)
}

// ProjectToken returns the project's domain ownership token, storing
// candidate first if the project has none.
func (r *DomainRepo) ProjectToken(ctx context.Context, projectID, candidate string) (string, error) {
	var tok string
	err := r.db.QueryRow(ctx, `UPDATE projects SET domain_token = COALESCE(domain_token, $2) WHERE id = $1
		RETURNING domain_token`, projectID, candidate).Scan(&tok)
	return tok, mapErr(err)
}

// CountByEnvironment counts an environment's domains.
func (r *DomainRepo) CountByEnvironment(ctx context.Context, environmentID string) (int, error) {
	var n int
	err := r.db.QueryRow(ctx, `SELECT count(*) FROM domains WHERE environment_id = $1`, environmentID).Scan(&n)
	return n, mapErr(err)
}
