// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

// EnvVar is one variable of a project for one scope. Value is plaintext in
// Go and sealed in the table; it is filled only by the methods that reveal
// it (GetWithValue, ListWithValues).
type EnvVar struct {
	ID        string    `db:"id"`
	ProjectID string    `db:"project_id"`
	Key       string    `db:"key"`
	Kind      string    `db:"kind"`
	Scope     string    `db:"scope"`
	CreatedAt time.Time `db:"created_at"`
	UpdatedAt time.Time `db:"updated_at"`
	UpdatedBy *string   `db:"updated_by"`
	Value     string    `db:"-"`
	// Source is SourceValue, or SourceExternal: the variable is a reference
	// to a remote secret that External Secrets Operator reads (WP-28), and
	// Value is empty.
	Source      string  `db:"source"`
	ExtStore    *string `db:"ext_store"`
	ExtKey      *string `db:"ext_key"`
	ExtProperty *string `db:"ext_property"`
}

// Env var sources.
const (
	SourceValue    = "value"
	SourceExternal = "external"
)

// EnvVarRepo stores env vars, sealing values with the Store's Envelope.
type EnvVarRepo struct{ base }

func envVarAAD(id string) string { return "env_vars.value_encrypted:" + id }

// Create inserts v with its plaintext Value. A second variable with the same
// key and scope is ErrConflict.
func (r *EnvVarRepo) Create(ctx context.Context, v EnvVar) (EnvVar, error) {
	v.ID = idOr(v.ID, PrefixEnvVar)
	sealed, err := r.seal(ctx, v.Value, envVarAAD(v.ID))
	if err != nil {
		return EnvVar{}, err
	}
	if v.Source == "" {
		v.Source = SourceValue
	}
	out, err := one[EnvVar](ctx, r.db, insertSQL("env_vars", []string{"id", "project_id", "key", "value_encrypted", "kind",
		"scope", "updated_by", "source", "ext_store", "ext_key", "ext_property"}, colsOf[EnvVar]()), v.ID, v.ProjectID, v.Key,
		sealed, v.Kind, v.Scope, v.UpdatedBy, v.Source, v.ExtStore, v.ExtKey, v.ExtProperty)
	out.Value = v.Value
	return out, err
}

// Get returns a variable without its value.
func (r *EnvVarRepo) Get(ctx context.Context, id string) (EnvVar, error) {
	return one[EnvVar](ctx, r.db, `SELECT `+colsOf[EnvVar]()+` FROM env_vars WHERE id = $1`, id)
}

type sealedEnvVar struct {
	EnvVar
	Sealed []byte `db:"value_encrypted"`
}

// GetWithValue returns a variable with its decrypted value.
func (r *EnvVarRepo) GetWithValue(ctx context.Context, id string) (EnvVar, error) {
	s, err := one[sealedEnvVar](ctx, r.db, `SELECT `+colsOf[EnvVar]()+`, value_encrypted FROM env_vars WHERE id = $1`, id)
	if err != nil {
		return EnvVar{}, err
	}
	return r.reveal(ctx, s)
}

func (r *EnvVarRepo) reveal(ctx context.Context, s sealedEnvVar) (EnvVar, error) {
	v := s.EnvVar
	pt, err := r.open(ctx, s.Sealed, envVarAAD(v.ID))
	if err != nil {
		return EnvVar{}, err
	}
	v.Value = pt
	return v, nil
}

// ListByProject lists a project's variables without values, by key and
// scope.
func (r *EnvVarRepo) ListByProject(ctx context.Context, projectID string) ([]EnvVar, error) {
	return many[EnvVar](ctx, r.db, `SELECT `+colsOf[EnvVar]()+` FROM env_vars WHERE project_id = $1 ORDER BY key, scope`, projectID)
}

// ListWithValues lists a project's variables with decrypted values, for
// building and deploying.
func (r *EnvVarRepo) ListWithValues(ctx context.Context, projectID string) ([]EnvVar, error) {
	rows, err := many[sealedEnvVar](ctx, r.db, `SELECT `+colsOf[EnvVar]()+`, value_encrypted FROM env_vars
		WHERE project_id = $1 ORDER BY key, scope`, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]EnvVar, 0, len(rows))
	for _, s := range rows {
		v, err := r.reveal(ctx, s)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Update replaces a variable's value and kind; the variable is a plain value
// afterwards, even if it referenced a remote secret.
func (r *EnvVarRepo) Update(ctx context.Context, id, value, kind string, updatedBy *string) (EnvVar, error) {
	sealed, err := r.seal(ctx, value, envVarAAD(id))
	if err != nil {
		return EnvVar{}, err
	}
	out, err := one[EnvVar](ctx, r.db, `UPDATE env_vars SET value_encrypted = $2, kind = $3, updated_by = $4,
		updated_at = now(), source = 'value', ext_store = NULL, ext_key = NULL, ext_property = NULL
		WHERE id = $1 RETURNING `+colsOf[EnvVar](), id, sealed, kind, updatedBy)
	out.Value = value
	return out, err
}

// UpdateExternal makes a variable a reference to the remote secret ext (its
// Ext* fields), keeping its key and scope.
func (r *EnvVarRepo) UpdateExternal(ctx context.Context, id string, ext EnvVar, updatedBy *string) (EnvVar, error) {
	sealed, err := r.seal(ctx, "", envVarAAD(id))
	if err != nil {
		return EnvVar{}, err
	}
	return one[EnvVar](ctx, r.db, `UPDATE env_vars SET value_encrypted = $2, kind = $3, updated_by = $4,
		updated_at = now(), source = 'external', ext_store = $5, ext_key = $6, ext_property = $7
		WHERE id = $1 RETURNING `+colsOf[EnvVar](), id, sealed, ext.Kind, updatedBy, ext.ExtStore, ext.ExtKey, ext.ExtProperty)
}

// Delete removes a variable.
func (r *EnvVarRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM env_vars WHERE id = $1`, id)
}

// Rewrap re-wraps every sealed env var value under the current install key
// (key rotation); values are not decrypted with the data key or changed.
// It returns how many rows it rewrote.
func (r *EnvVarRepo) Rewrap(ctx context.Context) (int, error) {
	if r.env == nil {
		return 0, ErrNoKeys
	}
	type row struct {
		ID     string `db:"id"`
		Sealed []byte `db:"value_encrypted"`
	}
	rows, err := many[row](ctx, r.db, `SELECT id, value_encrypted FROM env_vars ORDER BY id`)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, v := range rows {
		re, err := r.env.Rewrap(ctx, v.Sealed)
		if err != nil {
			return n, err
		}
		if string(re) == string(v.Sealed) {
			continue
		}
		if err := execOne(ctx, r.db, `UPDATE env_vars SET value_encrypted = $2 WHERE id = $1`, v.ID, re); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
