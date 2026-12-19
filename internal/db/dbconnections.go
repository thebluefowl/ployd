// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

// DBConnection is a team's external database (WP-23). URL and Token are
// plaintext in Go and sealed in the table; they are filled only by the
// methods that reveal them (GetWithSecrets, PendingChecks, LinkedValues).
type DBConnection struct {
	ID               string     `db:"id"`
	TeamID           string     `db:"team_id"`
	Name             string     `db:"name"`
	Engine           string     `db:"engine"`
	TLSMode          string     `db:"tls_mode"`
	LastCheckAt      *time.Time `db:"last_check_at"`
	LastCheckOK      *bool      `db:"last_check_ok"`
	LastCheckNote    *string    `db:"last_check_note"`
	CheckRequestedAt *time.Time `db:"check_requested_at"`
	HasToken         bool       `db:"has_token"`
	CreatedBy        *string    `db:"created_by"`
	CreatedAt        time.Time  `db:"created_at"`
	UpdatedAt        time.Time  `db:"updated_at"`
	URL              string     `db:"-"`
	Token            string     `db:"-"`
}

// dbcCols selects a DBConnection (has_token is computed).
const dbcCols = `id, team_id, name, engine, tls_mode, last_check_at, last_check_ok, last_check_note,
	check_requested_at, token_encrypted IS NOT NULL AS has_token, created_by, created_at, updated_at`

// ProjectDBLink exposes a connection to a project as a runtime variable in
// one scope (production, preview or branch:<name>).
type ProjectDBLink struct {
	ID             string    `db:"id"`
	ProjectID      string    `db:"project_id"`
	DBConnectionID string    `db:"db_connection_id"`
	EnvVarName     string    `db:"env_var_name"`
	Scope          string    `db:"scope"`
	CreatedBy      *string   `db:"created_by"`
	CreatedAt      time.Time `db:"created_at"`
	// From the connection (read by LinksByProject and GetLink).
	ConnectionName string `db:"connection_name"`
	Engine         string `db:"engine"`
}

const linkCols = `l.id, l.project_id, l.db_connection_id, l.env_var_name, l.scope, l.created_by, l.created_at,
	c.name AS connection_name, c.engine`

// LinkedDB is one link of a project with its connection's secrets, for
// materialising runtime env.
type LinkedDB struct {
	EnvVarName string
	Scope      string
	Engine     string
	TLSMode    string
	URL        string
	Token      string
}

// DBConnectionRepo stores external database connections and their links.
type DBConnectionRepo struct{ base }

func dbcAAD(id string) string   { return "db_connections.url_encrypted:" + id }
func tokenAAD(id string) string { return "db_connections.token_encrypted:" + id }

type sealedDBC struct {
	DBConnection
	SealedURL   []byte `db:"url_encrypted"`
	SealedToken []byte `db:"token_encrypted"`
}

func (r *DBConnectionRepo) sealBoth(ctx context.Context, c DBConnection) ([]byte, []byte, error) {
	u, err := r.seal(ctx, c.URL, dbcAAD(c.ID))
	if err != nil {
		return nil, nil, err
	}
	if c.Token == "" {
		return u, nil, nil
	}
	t, err := r.seal(ctx, c.Token, tokenAAD(c.ID))
	return u, t, err
}

func (r *DBConnectionRepo) reveal(ctx context.Context, s sealedDBC) (DBConnection, error) {
	c := s.DBConnection
	var err error
	if c.URL, err = r.open(ctx, s.SealedURL, dbcAAD(c.ID)); err != nil {
		return DBConnection{}, err
	}
	if s.SealedToken != nil {
		if c.Token, err = r.open(ctx, s.SealedToken, tokenAAD(c.ID)); err != nil {
			return DBConnection{}, err
		}
	}
	return c, nil
}

// Create inserts c with its plaintext URL (and Token). requestCheck asks
// for a reachability test at once.
func (r *DBConnectionRepo) Create(ctx context.Context, c DBConnection, requestCheck bool) (DBConnection, error) {
	c.ID = idOr(c.ID, PrefixDBConnection)
	if c.TLSMode == "" {
		c.TLSMode = "require"
	}
	u, t, err := r.sealBoth(ctx, c)
	if err != nil {
		return DBConnection{}, err
	}
	out, err := one[DBConnection](ctx, r.db, `INSERT INTO db_connections (id, team_id, name, engine, url_encrypted,
		token_encrypted, tls_mode, created_by, check_requested_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $9 THEN now() END) RETURNING `+dbcCols,
		c.ID, c.TeamID, c.Name, c.Engine, u, t, c.TLSMode, c.CreatedBy, requestCheck)
	out.URL, out.Token = c.URL, c.Token
	return out, err
}

// Get returns a connection without its secrets.
func (r *DBConnectionRepo) Get(ctx context.Context, id string) (DBConnection, error) {
	return one[DBConnection](ctx, r.db, `SELECT `+dbcCols+` FROM db_connections WHERE id = $1`, id)
}

// GetWithSecrets returns a connection with its decrypted URL and token.
func (r *DBConnectionRepo) GetWithSecrets(ctx context.Context, id string) (DBConnection, error) {
	s, err := one[sealedDBC](ctx, r.db, `SELECT `+dbcCols+`, url_encrypted, token_encrypted FROM db_connections
		WHERE id = $1`, id)
	if err != nil {
		return DBConnection{}, err
	}
	return r.reveal(ctx, s)
}

// ListByTeam lists a team's connections without secrets, by name.
func (r *DBConnectionRepo) ListByTeam(ctx context.Context, teamID string) ([]DBConnection, error) {
	return many[DBConnection](ctx, r.db, `SELECT `+dbcCols+` FROM db_connections WHERE team_id = $1 ORDER BY name`, teamID)
}

// Update writes c's name, URL, token and TLS mode (c carries its secrets,
// as GetWithSecrets returned them and the caller changed them).
// requestCheck asks for a new reachability test.
func (r *DBConnectionRepo) Update(ctx context.Context, c DBConnection, requestCheck bool) (DBConnection, error) {
	u, t, err := r.sealBoth(ctx, c)
	if err != nil {
		return DBConnection{}, err
	}
	out, err := one[DBConnection](ctx, r.db, `UPDATE db_connections SET name = $2, url_encrypted = $3,
		token_encrypted = $4, tls_mode = $5, updated_at = now(),
		check_requested_at = CASE WHEN $6 THEN now() ELSE check_requested_at END
		WHERE id = $1 RETURNING `+dbcCols, c.ID, c.Name, u, t, c.TLSMode, requestCheck)
	out.URL, out.Token = c.URL, c.Token
	return out, err
}

// RequestCheck asks for a reachability test of a connection.
func (r *DBConnectionRepo) RequestCheck(ctx context.Context, id string) (DBConnection, error) {
	return one[DBConnection](ctx, r.db, `UPDATE db_connections SET check_requested_at = now() WHERE id = $1
		RETURNING `+dbcCols, id)
}

// PendingCheck is a connection whose test is wanted, with its secrets and
// the team namespace the test runs in.
type PendingCheck struct {
	DBConnection
	Namespace string
}

// PendingChecks lists the connections with a test requested, oldest
// request first, with their secrets (ployd-operator derives the address to
// test from the URL; credentials never reach the test pod).
func (r *DBConnectionRepo) PendingChecks(ctx context.Context, limit int) ([]PendingCheck, error) {
	type row struct {
		sealedDBC
		Namespace string `db:"namespace"`
	}
	rows, err := many[row](ctx, r.db, `SELECT `+prefixed("c", dbcColsPlain)+`, c.token_encrypted IS NOT NULL AS has_token,
		c.url_encrypted, c.token_encrypted, t.namespace
		FROM db_connections c JOIN teams t ON t.id = c.team_id
		WHERE c.check_requested_at IS NOT NULL ORDER BY c.check_requested_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	out := make([]PendingCheck, 0, len(rows))
	for _, s := range rows {
		c, err := r.reveal(ctx, s.sealedDBC)
		if err != nil {
			return nil, err
		}
		out = append(out, PendingCheck{DBConnection: c, Namespace: s.Namespace})
	}
	return out, nil
}

// dbcColsPlain is dbcCols without the computed column.
const dbcColsPlain = `id, team_id, name, engine, tls_mode, last_check_at, last_check_ok, last_check_note, check_requested_at, created_by, created_at, updated_at`

// FinishCheck records a test's result and clears the request, only if the
// request is still the one tested (requested): a newer request stays and
// is tested again. It reports whether it wrote.
func (r *DBConnectionRepo) FinishCheck(ctx context.Context, id string, requested time.Time, ok bool, note string, at time.Time) (bool, error) {
	tag, err := r.db.Exec(ctx, `UPDATE db_connections SET last_check_at = $3, last_check_ok = $4, last_check_note = $5,
		check_requested_at = NULL WHERE id = $1 AND check_requested_at = $2`, id, requested, at, ok, note)
	if err != nil {
		return false, mapErr(err)
	}
	return tag.RowsAffected() == 1, nil
}

// RecordCheck stores the result of a connection check without touching a
// pending request.
func (r *DBConnectionRepo) RecordCheck(ctx context.Context, id string, ok bool, note *string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE db_connections SET last_check_at = $2, last_check_ok = $3, last_check_note = $4
		WHERE id = $1`, id, at, ok, note)
}

// Delete removes a connection and its links.
func (r *DBConnectionRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM db_connections WHERE id = $1`, id)
}

// LinkCounts returns how many links each of a team's connections has.
func (r *DBConnectionRepo) LinkCounts(ctx context.Context, teamID string) (map[string]int, error) {
	type row struct {
		ID string `db:"db_connection_id"`
		N  int    `db:"n"`
	}
	rows, err := many[row](ctx, r.db, `SELECT l.db_connection_id, count(*)::int AS n FROM project_db_links l
		JOIN db_connections c ON c.id = l.db_connection_id WHERE c.team_id = $1 GROUP BY 1`, teamID)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, r := range rows {
		out[r.ID] = r.N
	}
	return out, nil
}

// CreateLink inserts a link. The same variable in the same scope of a
// project twice is ErrConflict.
func (r *DBConnectionRepo) CreateLink(ctx context.Context, l ProjectDBLink) (ProjectDBLink, error) {
	l.ID = idOr(l.ID, PrefixDBLink)
	if err := execOne(ctx, r.db, `INSERT INTO project_db_links (id, project_id, db_connection_id, env_var_name, scope,
		created_by) VALUES ($1, $2, $3, $4, $5, $6)`, l.ID, l.ProjectID, l.DBConnectionID, l.EnvVarName, l.Scope,
		l.CreatedBy); err != nil {
		return ProjectDBLink{}, err
	}
	return r.GetLink(ctx, l.ID)
}

// GetLink returns one link.
func (r *DBConnectionRepo) GetLink(ctx context.Context, id string) (ProjectDBLink, error) {
	return one[ProjectDBLink](ctx, r.db, `SELECT `+linkCols+` FROM project_db_links l
		JOIN db_connections c ON c.id = l.db_connection_id WHERE l.id = $1`, id)
}

// LinksByProject lists a project's links by variable and scope.
func (r *DBConnectionRepo) LinksByProject(ctx context.Context, projectID string) ([]ProjectDBLink, error) {
	return many[ProjectDBLink](ctx, r.db, `SELECT `+linkCols+` FROM project_db_links l
		JOIN db_connections c ON c.id = l.db_connection_id WHERE l.project_id = $1 ORDER BY l.env_var_name, l.scope`, projectID)
}

// DeleteLink removes a link.
func (r *DBConnectionRepo) DeleteLink(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM project_db_links WHERE id = $1`, id)
}

// LinkedValues returns a project's links with their connections' decrypted
// URLs and tokens, for building an environment's runtime env.
func (r *DBConnectionRepo) LinkedValues(ctx context.Context, projectID string) ([]LinkedDB, error) {
	type row struct {
		sealedDBC
		EnvVarName string `db:"env_var_name"`
		Scope      string `db:"scope"`
	}
	rows, err := many[row](ctx, r.db, `SELECT `+prefixed("c", dbcColsPlain)+`, c.token_encrypted IS NOT NULL AS has_token,
		c.url_encrypted, c.token_encrypted, l.env_var_name, l.scope
		FROM project_db_links l JOIN db_connections c ON c.id = l.db_connection_id
		WHERE l.project_id = $1 ORDER BY l.env_var_name, l.scope`, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]LinkedDB, 0, len(rows))
	for _, s := range rows {
		c, err := r.reveal(ctx, s.sealedDBC)
		if err != nil {
			return nil, err
		}
		out = append(out, LinkedDB{EnvVarName: s.EnvVarName, Scope: s.Scope, Engine: c.Engine, TLSMode: c.TLSMode,
			URL: c.URL, Token: c.Token})
	}
	return out, nil
}
