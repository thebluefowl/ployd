// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import "testing"

func TestLRUEvictsLeastRecentlyUsedByWeight(t *testing.T) {
	l := newLRU[int](10)
	l.insert("a", 1, 4)
	l.insert("b", 2, 4)
	if v, ok := l.get("a"); !ok || v != 1 {
		t.Fatalf("a = %v %v", v, ok)
	}
	l.insert("c", 3, 4) // evicts b, the least recently used
	if _, ok := l.get("b"); ok {
		t.Fatal("b should be evicted")
	}
	if v, _ := l.get("a"); v != 1 {
		t.Fatal("a evicted")
	}
	if v, _ := l.get("c"); v != 3 {
		t.Fatal("c missing")
	}
	if l.weight != 8 {
		t.Fatalf("weight %d", l.weight)
	}
	l.insert("huge", 9, 11)
	if _, ok := l.get("huge"); ok {
		t.Fatal("oversize entry kept")
	}
	l.remove("a")
	if l.len() != 1 {
		t.Fatalf("len %d", l.len())
	}
}
