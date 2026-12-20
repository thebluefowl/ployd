// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package usage holds what ployd-build and ployd-api share about a team's
// usage (WP-22): the accounting period and the build-limit rules. Build
// minutes come from the builds table (started_at to finished_at, or now for
// a running build) per calendar month in UTC.
package usage

import (
	"fmt"
	"time"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// WarnPercent and FullPercent are the thresholds a usage.warning event is
// sent at, once per team, metric and period.
const (
	WarnPercent = 80
	FullPercent = 100
)

// Period is the calendar month (UTC) containing now: its start, its end
// (exclusive) and its key ("2026-12").
func Period(now time.Time) (start, end time.Time, key string) {
	now = now.UTC()
	start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0), start.Format("2006-01")
}

// Percent is used as a whole percent of limit; 0 when there is no limit.
func Percent(used, limit float64) int {
	if limit <= 0 {
		return 0
	}
	return int(used / limit * 100)
}

// QueueReason is why a team's queued builds wait, or "" when they may
// start: the team's build-minute limit is spent (seconds is this period's
// usage), or its concurrent-build limit is reached. q is the team's own
// quota overrides.
func QueueReason(q v1alpha1.TeamQuotaSpec, seconds float64, running int, periodEnd time.Time) string {
	if q.BuildMinutes > 0 && seconds >= float64(q.BuildMinutes)*60 {
		return fmt.Sprintf("build-minute limit reached (%d of %d minutes used this month); builds start when the limit is raised or on %s",
			int(seconds/60), q.BuildMinutes, periodEnd.Format("2006-01-02"))
	}
	if q.ConcurrentBuilds > 0 && running >= int(q.ConcurrentBuilds) {
		return fmt.Sprintf("concurrent build limit reached (%d running); the build starts when one finishes", running)
	}
	return ""
}
