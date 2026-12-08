// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"strings"
)

// seal encrypts a secret column value. aad names the row and column, so a
// sealed value copied to another row does not open.
func (b base) seal(ctx context.Context, plaintext, aad string) ([]byte, error) {
	if b.env == nil {
		return nil, ErrNoKeys
	}
	return b.env.Seal(ctx, []byte(plaintext), []byte(aad))
}

func (b base) open(ctx context.Context, sealed []byte, aad string) (string, error) {
	if b.env == nil {
		return "", ErrNoKeys
	}
	pt, err := b.env.Open(ctx, sealed, []byte(aad))
	return string(pt), err
}

// prefixed qualifies each column of a column list with alias.
func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ", ")
	for i, p := range parts {
		parts[i] = alias + "." + p
	}
	return strings.Join(parts, ", ")
}
