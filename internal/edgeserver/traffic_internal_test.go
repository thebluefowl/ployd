// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver

import "testing"

func TestOpenConnectionsSumAcrossReplicas(t *testing.T) {
	s := New(Config{})
	a, b := &subscriber{}, &subscriber{}
	s.open[a] = map[string]uint32{"env_1": 2}
	s.open[b] = map[string]uint32{"env_1": 1, "env_2": 4}
	if got := s.openSumLocked("env_1"); got != 3 {
		t.Fatalf("env_1 = %d, want 3", got)
	}
	delete(s.open, a)
	if got := s.openSumLocked("env_1"); got != 1 {
		t.Fatalf("env_1 after a left = %d, want 1", got)
	}
}
