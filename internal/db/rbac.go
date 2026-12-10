// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import "context"

// Lock takes a row lock on team id until the transaction ends. Every
// membership or role change of a team takes it first, so two concurrent
// changes cannot both pass the "a member keeps roles:manage" check (WP-18b).
func (r *TeamRepo) Lock(ctx context.Context, id string) error {
	var got string
	err := r.db.QueryRow(ctx, `SELECT id FROM teams WHERE id = $1 FOR UPDATE`, id).Scan(&got)
	return mapErr(err)
}

// CountByRole counts the team API tokens holding roleID.
func (r *TokenRepo) CountByRole(ctx context.Context, roleID string) (int, error) {
	var n int
	err := r.db.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE role_id = $1`, roleID).Scan(&n)
	return n, mapErr(err)
}

// CountProjects counts a team's projects (a team is deleted only when it
// has none).
func (r *TeamRepo) CountProjects(ctx context.Context, id string) (int, error) {
	var n int
	err := r.db.QueryRow(ctx, `SELECT count(*) FROM projects WHERE team_id = $1`, id).Scan(&n)
	return n, mapErr(err)
}

// DeleteMembersAndTokens removes a team's memberships and team API tokens
// (they hold its roles, which a team delete would otherwise be refused
// for).
func (r *TeamRepo) DeleteMembersAndTokens(ctx context.Context, id string) error {
	if _, err := r.db.Exec(ctx, `DELETE FROM api_tokens WHERE team_id = $1`, id); err != nil {
		return mapErr(err)
	}
	_, err := r.db.Exec(ctx, `DELETE FROM memberships WHERE team_id = $1`, id)
	return mapErr(err)
}
