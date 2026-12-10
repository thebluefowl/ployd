// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
)

// PreviewKeyID is the id of the preview signing key (one per install;
// rotation would add another id and keep the old one until its tokens
// expire).
const PreviewKeyID = "pk1"

// PreviewSigningKey returns the install's Ed25519 seed for preview access
// tokens (migration 00100), creating it with generate the first time. The
// seed is sealed with the install key; without one this is ErrNoKeys.
// Concurrent first calls agree on one key (the insert does nothing when
// another replica won).
func (s *Store) PreviewSigningKey(ctx context.Context, generate func() ([]byte, error)) (string, []byte, error) {
	b := base{db: s.Pool, env: s.env}
	aad := "preview_signing_keys:" + PreviewKeyID
	read := func() ([]byte, error) {
		var sealed []byte
		if err := s.Pool.QueryRow(ctx, `SELECT private_key_encrypted FROM preview_signing_keys WHERE id = $1`,
			PreviewKeyID).Scan(&sealed); err != nil {
			return nil, mapErr(err)
		}
		pt, err := b.open(ctx, sealed, aad)
		if err != nil {
			return nil, err
		}
		return base64.StdEncoding.DecodeString(pt)
	}
	seed, err := read()
	if err == nil {
		return PreviewKeyID, seed, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return "", nil, err
	}
	fresh, err := generate()
	if err != nil {
		return "", nil, err
	}
	sealed, err := b.seal(ctx, base64.StdEncoding.EncodeToString(fresh), aad)
	if err != nil {
		return "", nil, err
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO preview_signing_keys (id, private_key_encrypted) VALUES ($1, $2)
		ON CONFLICT (id) DO NOTHING`, PreviewKeyID, sealed); err != nil {
		return "", nil, fmt.Errorf("db: store preview signing key: %w", err)
	}
	if seed, err = read(); err != nil {
		return "", nil, err
	}
	return PreviewKeyID, seed, nil
}
