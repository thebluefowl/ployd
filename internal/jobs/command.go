// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs

// Command jobs (WP-19b, main.md Jobs): a command run with /bin/sh -c on the
// production release's image, as a Kubernetes Job in the team namespace
// (from a CronJob with concurrencyPolicy Forbid when scheduled, one Job per
// "run now"). ployd-operator renders and watches them
// (internal/operator/commandjob.go); ployd-api stores them and asks for a
// run now through the outbox (OutboxJobRun).
const (
	// DefaultCommandTimeoutSeconds is a command job's timeout when none is
	// set: the Kubernetes Job's activeDeadlineSeconds (1 h).
	DefaultCommandTimeoutSeconds = 3600
	// MaxCommandTimeoutSeconds bounds a command job's timeout (24 h).
	MaxCommandTimeoutSeconds = 86400
	// DefaultCommandRetries is a command job's retries when none is set:
	// the Kubernetes Job's backoffLimit (one retry).
	DefaultCommandRetries = 1
	// OutboxJobRun is the outbox kind of a command job's "run now"; the
	// object is the run ID (the row ployd-api inserted as running).
	OutboxJobRun = "job_run"
)
