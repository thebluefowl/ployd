// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan

import (
	"fmt"
	"regexp"
	"time"
)

// Job is one ployd.toml [[jobs]] entry, carried in the plan so it lands in
// the release's resolved config ("jobs"). ployd-api imports the production
// release's jobs (WP-19a, internal/jobs): jobs follow production.
type Job struct {
	Name     string `toml:"name" json:"name"`
	Schedule string `toml:"schedule" json:"schedule,omitempty"`
	Timezone string `toml:"timezone" json:"timezone,omitempty"`
	// Path makes an HTTP job; Command a command job (Phase 3).
	Path    string `toml:"path" json:"path,omitempty"`
	Method  string `toml:"method" json:"method,omitempty"`
	Command string `toml:"command" json:"command,omitempty"`
	// Timeout is a Go duration; empty is the route timeout (HTTP) or 1h.
	Timeout string `toml:"timeout" json:"timeout,omitempty"`
	// Retries defaults to 1 (contracts/ployd.schema.json).
	Retries *int `toml:"retries" json:"retries,omitempty"`
}

var (
	jobNameRE     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,50}[a-z0-9])?$`)
	jobScheduleRE = regexp.MustCompile(`^\S+( \S+){4}$`)
	durationRE    = regexp.MustCompile(`^([0-9]+(ms|s|m|h))+$`)
)

// resolveJobs checks ployd.toml's jobs against the schema's rules and fills
// the defaults (method GET, retries 1).
func resolveJobs(in []Job) ([]Job, error) {
	if len(in) == 0 {
		return nil, nil
	}
	seen := map[string]bool{}
	out := make([]Job, 0, len(in))
	for _, j := range in {
		if !jobNameRE.MatchString(j.Name) {
			return nil, fmt.Errorf("plan: ployd.toml: job name %q is not lowercase letters, digits and dashes", j.Name)
		}
		if seen[j.Name] {
			return nil, fmt.Errorf("plan: ployd.toml: job %q is defined twice", j.Name)
		}
		seen[j.Name] = true
		if (j.Path == "") == (j.Command == "") {
			return nil, fmt.Errorf("plan: ployd.toml: job %q needs exactly one of path and command", j.Name)
		}
		if j.Path != "" && j.Path[0] != '/' {
			return nil, fmt.Errorf("plan: ployd.toml: job %q: path must start with /", j.Name)
		}
		if j.Schedule != "" && !jobScheduleRE.MatchString(j.Schedule) {
			return nil, fmt.Errorf("plan: ployd.toml: job %q: schedule %q is not a five-field cron", j.Name, j.Schedule)
		}
		if j.Timezone != "" {
			if _, err := time.LoadLocation(j.Timezone); err != nil {
				return nil, fmt.Errorf("plan: ployd.toml: job %q: timezone: %w", j.Name, err)
			}
		}
		switch j.Method {
		case "":
			if j.Path != "" {
				j.Method = "GET"
			}
		case "GET", "POST":
		default:
			return nil, fmt.Errorf("plan: ployd.toml: job %q: method must be GET or POST", j.Name)
		}
		if j.Timeout != "" && !durationRE.MatchString(j.Timeout) {
			return nil, fmt.Errorf("plan: ployd.toml: job %q: timeout %q is not a duration like 90s", j.Name, j.Timeout)
		}
		if j.Retries == nil {
			one := 1
			j.Retries = &one
		} else if *j.Retries < 0 || *j.Retries > 5 {
			return nil, fmt.Errorf("plan: ployd.toml: job %q: retries must be 0 to 5", j.Name)
		}
		out = append(out, j)
	}
	return out, nil
}
