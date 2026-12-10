// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package preflight checks, before Ployd is installed or upgraded, that the
// cluster can run it safely (WP-31): the CNI enforces NetworkPolicy, a
// default StorageClass exists, a builder node pool exists (warning only),
// the Gateway API CRDs are installed at a supported version, the DNS-01
// credentials work, the object store answers, an external Postgres is
// reachable and, with backup.enabled, CloudNativePG's barman-cloud plugin
// is installed. cmd/ployd-preflight runs it as a Helm pre-install and
// pre-upgrade hook Job; the report goes to the Job's log and to the
// ConfigMap "ployd-preflight" in the release namespace, which the admin
// area reads.
package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Status is a check's outcome.
type Status string

const (
	// Pass: the cluster meets the requirement.
	Pass Status = "pass"
	// Warn: Ployd installs, but something is missing or degraded; a strict
	// preflight refuses it.
	Warn Status = "warn"
	// Fail: the install is refused.
	Fail Status = "fail"
	// Skip: the check does not apply (or the admin skipped it).
	Skip Status = "skip"
)

// Result is one check's outcome.
type Result struct {
	Name    string   `json:"name"`
	Title   string   `json:"title"`
	Status  Status   `json:"status"`
	Message string   `json:"message"`
	Details []string `json:"details,omitempty"`
	// Duration in milliseconds.
	DurationMS int64 `json:"durationMs"`
}

// Check is one preflight check.
type Check interface {
	// Name is the check's stable id (used by preflight.skip).
	Name() string
	// Title is what the report prints.
	Title() string
	// Run returns the outcome; Name, Title and DurationMS are filled in by
	// the runner.
	Run(ctx context.Context) Result
}

// Report is a whole preflight run.
type Report struct {
	// Status is pass, warn or fail (fail also when strict and a check warned).
	Status     Status    `json:"status"`
	Strict     bool      `json:"strict"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	Results    []Result  `json:"results"`
}

// OK reports whether the install may go on.
func (r *Report) OK() bool { return r.Status != Fail }

// Count returns how many results have status s.
func (r *Report) Count(s Status) int {
	n := 0
	for _, res := range r.Results {
		if res.Status == s {
			n++
		}
	}
	return n
}

// Runner runs checks in order, each with its own timeout.
type Runner struct {
	Checks []Check
	// Skip names checks not to run (reported as skipped).
	Skip []string
	// Strict turns warnings into a failed preflight.
	Strict bool
	// Timeout per check (default 3 minutes).
	Timeout time.Duration
	// Progress, if set, receives each result as it finishes.
	Progress io.Writer
	// Now is the clock (tests).
	Now func() time.Time
}

// Run runs every check and returns the report.
func (r *Runner) Run(ctx context.Context) *Report {
	now := r.Now
	if now == nil {
		now = time.Now
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	rep := &Report{Strict: r.Strict, StartedAt: now().UTC()}
	for _, c := range r.Checks {
		var res Result
		start := now()
		if slices.Contains(r.Skip, c.Name()) {
			res = Result{Status: Skip, Message: "skipped by preflight.skip"}
		} else {
			res = runOne(ctx, c, timeout)
		}
		res.Name, res.Title = c.Name(), c.Title()
		res.DurationMS = now().Sub(start).Milliseconds()
		rep.Results = append(rep.Results, res)
		if r.Progress != nil {
			_, _ = fmt.Fprintln(r.Progress, line(res))
		}
	}
	rep.FinishedAt = now().UTC()
	rep.Status = Pass
	switch {
	case rep.Count(Fail) > 0, r.Strict && rep.Count(Warn) > 0:
		rep.Status = Fail
	case rep.Count(Warn) > 0:
		rep.Status = Warn
	}
	return rep
}

// runOne runs a check with a timeout; a panic is a failure, not a crash.
func runOne(ctx context.Context, c Check, timeout time.Duration) (res Result) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			res = Result{Status: Fail, Message: fmt.Sprintf("check crashed: %v", p)}
		}
	}()
	res = c.Run(ctx)
	if res.Status == "" {
		res.Status = Fail
		res.Message = "check returned no status: " + res.Message
	}
	return res
}

func line(r Result) string {
	s := fmt.Sprintf("  %-4s  %-22s %s", strings.ToUpper(string(r.Status)), r.Title, r.Message)
	for _, d := range r.Details {
		s += "\n        " + strings.Repeat(" ", 23) + "- " + d
	}
	return s
}

// Text renders the report for people (the Job's log, NOTES, the ConfigMap).
func (r *Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Ployd preflight (strict=%t), %s\n", r.Strict, r.StartedAt.Format(time.RFC3339))
	for _, res := range r.Results {
		b.WriteString(line(res))
		b.WriteByte('\n')
	}
	verdict := map[Status]string{Pass: "PASSED", Warn: "PASSED WITH WARNINGS", Fail: "FAILED"}[r.Status]
	fmt.Fprintf(&b, "Result: %s (%d passed, %d warnings, %d failed, %d skipped)\n",
		verdict, r.Count(Pass), r.Count(Warn), r.Count(Fail), r.Count(Skip))
	if r.Status == Fail {
		if r.Strict && r.Count(Fail) == 0 {
			b.WriteString("preflight.strict is on, so warnings refuse the install.\n")
		}
		b.WriteString("Fix the failed checks, or skip one with --set 'preflight.skip={<name>}' if you know why it fails.\n")
	}
	return b.String()
}

// JSON renders the report for the admin area.
func (r *Report) JSON() ([]byte, error) { return json.MarshalIndent(r, "", "  ") }

// pass, warn, fail and skip build results.
func pass(msg string, details ...string) Result {
	return Result{Status: Pass, Message: msg, Details: details}
}
func warn(msg string, details ...string) Result {
	return Result{Status: Warn, Message: msg, Details: details}
}
func fail(msg string, details ...string) Result {
	return Result{Status: Fail, Message: msg, Details: details}
}
func skip(msg string) Result { return Result{Status: Skip, Message: msg} }
