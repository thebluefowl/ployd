// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package usage

import (
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

func TestPeriodAndPercent(t *testing.T) {
	s, e, k := Period(time.Date(2026, 12, 31, 23, 59, 0, 0, time.FixedZone("x", 3600)))
	// 23:59 at +01:00 is 22:59 UTC on Dec 31: still December.
	if k != "2026-12" || !s.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !e.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%v %v %s", s, e, k)
	}
	if Percent(8, 10) != 80 || Percent(5, 0) != 0 {
		t.Fatal("percent")
	}
}

func TestQueueReason(t *testing.T) {
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	q := v1alpha1.TeamQuotaSpec{BuildMinutes: 10, ConcurrentBuilds: 2}
	if r := QueueReason(q, 599, 1, end); r != "" {
		t.Fatalf("under the limits: %q", r)
	}
	if r := QueueReason(q, 600, 0, end); !strings.Contains(r, "build-minute limit") || !strings.Contains(r, "2027-01-01") {
		t.Fatalf("minutes: %q", r)
	}
	if r := QueueReason(q, 0, 2, end); !strings.Contains(r, "concurrent build limit") {
		t.Fatalf("concurrent: %q", r)
	}
	if QueueReason(v1alpha1.TeamQuotaSpec{}, 1e9, 99, end) != "" {
		t.Fatal("no limits means no queue")
	}
}
