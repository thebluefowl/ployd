// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package jobs runs HTTP jobs (WP-19a): Vercel-style crons that call a path
// on a project's production app with Authorization: Bearer $CRON_SECRET.
// They need no pod: ployd-api's Scheduler fires them as River periodic jobs
// (only River's elected leader enqueues; any replica works them), rebuilt
// from the jobs table whenever it changes (NOTIFY ployd_jobs) and every
// poll interval.
//
//   - Runner sends one run: a Postgres advisory lock per job stops a run
//     from overlapping the previous one (the tick is then recorded as
//     skipped_overlap), the request goes to the production environment's
//     in-cluster Service through internal/egress (the same-team Service
//     exception), and status, duration, size and the first 4 KiB of the
//     body go into job_runs. Each run ends with a job.run.finished event; a
//     job that starts failing fires alert.fired, and alert.resolved once it
//     succeeds again.
//   - CronSecret is the project's production CRON_SECRET env var; when a
//     project with HTTP jobs has none, one is generated and stored as a
//     runtime env var so the app sees the value the scheduler sends.
//   - ImportRepoJobs makes a project's ployd.toml [[jobs]] (the production
//     release's resolved config) its defined_in_repo jobs: jobs follow
//     production, through deploys and rollbacks.
//   - Run history is kept HistoryDays (30 by default, an install setting).
//
// Command jobs (WP-19b) are stored, listed and imported here, but run by
// ployd-operator as Kubernetes Jobs (internal/operator/commandjob.go); its
// runs end with the same events (Emit).
package jobs

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // IANA zones in distroless images

	"github.com/robfig/cron/v3"
)

var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ParseSchedule parses a five-field cron, a macro (@hourly, ...) or an
// @every interval, in time zone tz (empty is UTC).
func ParseSchedule(spec, tz string) (cron.Schedule, error) {
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("time zone %q: %w", tz, err)
	}
	spec = strings.TrimSpace(spec)
	if strings.HasPrefix(spec, "CRON_TZ=") || strings.HasPrefix(spec, "TZ=") {
		return nil, errors.New("set the time zone in timeZone, not in the schedule")
	}
	return parser.Parse("CRON_TZ=" + tz + " " + spec)
}

var macros = map[string]bool{"@yearly": true, "@annually": true, "@monthly": true, "@weekly": true,
	"@daily": true, "@midnight": true, "@hourly": true}

// ValidateSchedule is what a user may set (the Job CRD's rule): a five-field
// cron or a macro, not @every.
func ValidateSchedule(spec, tz string) error {
	spec = strings.TrimSpace(spec)
	if strings.HasPrefix(spec, "@") {
		if !macros[spec] {
			return fmt.Errorf("schedule %q: use a five-field cron or @hourly, @daily, @weekly, @monthly, @yearly", spec)
		}
	} else if len(strings.Fields(spec)) != 5 {
		return fmt.Errorf("schedule %q is not a five-field cron (minute hour day month weekday)", spec)
	}
	if _, err := ParseSchedule(spec, tz); err != nil {
		return fmt.Errorf("schedule %q: %w", spec, err)
	}
	return nil
}
