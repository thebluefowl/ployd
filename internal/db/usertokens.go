// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

// UserToken is a personal API token (WP-18b): it acts as UserID, with that
// user's role in each team, limited to TeamIDs when not empty. Hash is a
// hash of the secret; the secret itself is never stored.
type UserToken struct {
	ID         string     `db:"id"`
	UserID     string     `db:"user_id"`
	Name       string     `db:"name"`
	Prefix     string     `db:"prefix"`
	Hash       []byte     `db:"hash"`
	TeamIDs    []string   `db:"team_ids"`
	CreatedAt  time.Time  `db:"created_at"`
	LastUsedAt *time.Time `db:"last_used_at"`
	ExpiresAt  *time.Time `db:"expires_at"`
}

// UserTokenRepo stores personal API tokens.
type UserTokenRepo struct{ base }

// UserTokens returns the personal token repository on r's connection.
func (r *Repos) UserTokens() *UserTokenRepo { return &UserTokenRepo{r.Users.base} }

// Create inserts t; an empty ID gets a new one.
func (r *UserTokenRepo) Create(ctx context.Context, t UserToken) (UserToken, error) {
	return one[UserToken](ctx, r.db, insertSQL("user_tokens",
		[]string{"id", "user_id", "name", "prefix", "hash", "team_ids", "expires_at"}, colsOf[UserToken]()),
		idOr(t.ID, PrefixToken), t.UserID, t.Name, t.Prefix, t.Hash, normIDs(t.TeamIDs), t.ExpiresAt)
}

// GetByHash finds the token whose secret hashes to hash. Expiry is the
// caller's check.
func (r *UserTokenRepo) GetByHash(ctx context.Context, hash []byte) (UserToken, error) {
	return one[UserToken](ctx, r.db, `SELECT `+colsOf[UserToken]()+` FROM user_tokens WHERE hash = $1`, hash)
}

// ListByUser lists a user's tokens, newest first.
func (r *UserTokenRepo) ListByUser(ctx context.Context, userID string) ([]UserToken, error) {
	return many[UserToken](ctx, r.db, `SELECT `+colsOf[UserToken]()+` FROM user_tokens WHERE user_id = $1
		ORDER BY id DESC`, userID)
}

// Touch records that the token was used at.
func (r *UserTokenRepo) Touch(ctx context.Context, id string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE user_tokens SET last_used_at = $2 WHERE id = $1`, id, at)
}

// Delete revokes userID's token id (ErrNotFound when it is not theirs).
func (r *UserTokenRepo) Delete(ctx context.Context, userID, id string) error {
	return execOne(ctx, r.db, `DELETE FROM user_tokens WHERE id = $1 AND user_id = $2`, id, userID)
}
