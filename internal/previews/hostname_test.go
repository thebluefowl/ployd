// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package previews

import (
	"strings"
	"testing"
)

func TestUniqueHostname(t *testing.T) {
	// project "a" with branch "b-pr-3" and project "a-b" PR 3 want one name.
	if BranchHostname("a", "b-pr-3", "p.test") != PRHostname("a-b", 3, "p.test") {
		t.Fatal("the collision this guards against no longer exists")
	}
	h := BranchHostname("a", "b-pr-3", "p.test")
	u1, u2 := uniqueHostname(h, "prj_1"), uniqueHostname(h, "prj_2")
	if u1 == h || u1 == u2 || !strings.HasPrefix(u1, "a-b-pr-3-") || !strings.HasSuffix(u1, ".p.test") {
		t.Fatalf("unique hostnames %q %q", u1, u2)
	}
	long := uniqueHostname(BranchHostname(strings.Repeat("p", 60), "x", "p.test"), "prj_1")
	if l := strings.Index(long, "."); l > 63 {
		t.Fatalf("label too long: %s", long)
	}
}
