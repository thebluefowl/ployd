// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKeysAndHashes(t *testing.T) {
	for k, want := range map[string]bool{
		"manifests/rel_abc.json": true, "manifests/../etc/passwd": false, "/abs": false, "a b": false, "": false,
	} {
		mustEq(t, "ValidKey "+k, ValidKey(k), want)
	}
	mustEq(t, "hash", ValidHash(strings.Repeat("a", 64)), true)
	mustEq(t, "upper", ValidHash(strings.Repeat("A", 64)), false)
	mustEq(t, "short", ValidHash("abc"), false)
}

func TestBlobIsVerifiedAndCached(t *testing.T) {
	s := newStore()
	h := s.putBlob([]byte("hello"))
	bad := strings.Repeat("0", 64)
	s.put("blobs/"+bad, []byte("not the right bytes"))
	c := NewContent(s, "", 1<<20, NewMetrics())

	for range 3 {
		b, err := c.Blob(t.Context(), h)
		if err != nil || string(b) != "hello" {
			t.Fatalf("Blob = %q, %v", b, err)
		}
	}
	mustEq(t, "store reads", s.gets["blobs/"+h], 1)
	if _, err := c.Blob(t.Context(), bad); err == nil {
		t.Error("a blob that does not match its hash was accepted")
	}
	if _, err := c.Blob(t.Context(), "../x"); err == nil {
		t.Error("an invalid hash was accepted")
	}
}

func TestConcurrentMissesFetchOnce(t *testing.T) {
	s := newStore()
	h := s.putBlob([]byte("shared"))
	c := NewContent(s, "", 1<<20, NewMetrics())
	done := make(chan error, 20)
	for range 20 {
		go func() { _, err := c.Blob(t.Context(), h); done <- err }()
	}
	for range 20 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if n := s.gets["blobs/"+h]; n > 2 {
		t.Errorf("%d store reads for one blob", n)
	}
}

func TestTrimDiskRemovesOldestFirst(t *testing.T) {
	dir := t.TempDir()
	c := NewContent(newStore(), dir, 1<<20, NewMetrics())
	base := time.Now().Add(-time.Hour)
	for i, n := range []string{"a", "b", "c"} {
		p := filepath.Join(dir, "cache", "blobs", n)
		if err := os.WriteFile(p, []byte("12345"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, base.Add(time.Duration(i)*time.Minute), base.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	c.TrimDisk(10)
	for n, want := range map[string]bool{"a": false, "b": true, "c": true} {
		_, err := os.Stat(filepath.Join(dir, "cache", "blobs", n))
		mustEq(t, "exists "+n, err == nil, want)
	}
}
