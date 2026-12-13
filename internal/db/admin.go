// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import "context"

// Queries of the platform admin area (WP-18 c).

// List returns a page of every user, oldest first.
func (r *UserRepo) List(ctx context.Context, p Page) ([]User, string, error) {
	l := p.limit()
	items, err := many[User](ctx, r.db, `SELECT `+colsOf[User]()+` FROM users
		WHERE ($1 = '' OR id > $1) ORDER BY id LIMIT $2`, p.After, l)
	return items, next(items, l, func(u User) string { return u.ID }), err
}

// UserTeam is one of a user's memberships with its team and role name.
type UserTeam struct {
	UserID     string
	Team       Team
	RoleID     string
	RoleName   string
	ProjectIDs []string
}

// ListTeamsOfUsers lists the memberships of userIDs, by team slug.
func (r *MembershipRepo) ListTeamsOfUsers(ctx context.Context, userIDs []string) ([]UserTeam, error) {
	rows, err := r.db.Query(ctx, `SELECT m.user_id, t.id, t.slug, t.name, t.namespace, t.quota, t.created_at,
		t.updated_at, ro.id, ro.name, m.project_ids
		FROM memberships m JOIN teams t ON t.id = m.team_id JOIN roles ro ON ro.id = m.role_id
		WHERE m.user_id = ANY($1) ORDER BY t.slug`, userIDs)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()
	var out []UserTeam
	for rows.Next() {
		var ut UserTeam
		t := &ut.Team
		if err := rows.Scan(&ut.UserID, &t.ID, &t.Slug, &t.Name, &t.Namespace, &t.Quota, &t.CreatedAt, &t.UpdatedAt,
			&ut.RoleID, &ut.RoleName, &ut.ProjectIDs); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, ut)
	}
	return out, mapErr(rows.Err())
}
