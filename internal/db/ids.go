// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"strings"

	"github.com/oklog/ulid/v2"
)

// ID prefixes (contracts/README.md). rol, dbc, wf, wfr and alr are added by
// WP-02 for tables the contracts did not name yet.
const (
	PrefixUser         = "usr"
	PrefixTeam         = "team"
	PrefixRole         = "rol"
	PrefixToken        = "tok"
	PrefixProject      = "prj"
	PrefixEnvironment  = "env"
	PrefixBuild        = "bld"
	PrefixRelease      = "rel"
	PrefixEnvVar       = "var"
	PrefixDomain       = "dom"
	PrefixDeployHook   = "hook"
	PrefixShareLink    = "shr"
	PrefixJob          = "job"
	PrefixJobRun       = "run"
	PrefixEvent        = "evt"
	PrefixDBConnection = "dbc"
	PrefixWorkflow     = "wf"
	PrefixWorkflowRun  = "wfr"
	PrefixAlertRule    = "alr"
	PrefixDBLink       = "dbl" // WP-23
	PrefixChannel      = "nch" // WP-20 b notification channel
)

// NewID returns "<prefix>_<lowercase ULID>". ULIDs sort by creation time
// (monotonic within a process), which list cursors rely on.
func NewID(prefix string) string {
	return prefix + "_" + strings.ToLower(ulid.Make().String())
}

func idOr(id, prefix string) string {
	if id != "" {
		return id
	}
	return NewID(prefix)
}
