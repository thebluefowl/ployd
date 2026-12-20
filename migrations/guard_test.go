// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package migrations

import (
	"errors"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestCheckVersions(t *testing.T) {
	src := []*goose.Source{{Version: 10}, {Version: 30}, {Version: 20}}
	for _, c := range []struct {
		cur  int64
		want error
	}{{0, nil}, {20, nil}, {30, nil}, {31, ErrDatabaseNewer}} {
		if err := checkVersions(c.cur, src); !errors.Is(err, c.want) {
			t.Errorf("cur %d: got %v, want %v", c.cur, err, c.want)
		}
	}
}
