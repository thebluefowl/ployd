// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package bench

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Sample is one timed push.
type Sample struct {
	Fixture string `json:"fixture"`
	Case    Case   `json:"case"`
	Run     int    `json:"run"`
	Commit  string `json:"commit,omitempty"`
	BuildID string `json:"buildId,omitempty"`
	// Status is the build's final status (succeeded, skipped, failed...).
	Status string `json:"status,omitempty"`
	// PushAt is push received: the webhook answered 2xx (Cold: the build
	// request answered 201).
	PushAt time.Time `json:"pushAt"`
	// From the events table (zero when the event was not seen).
	BuildStarted    time.Time `json:"buildStarted,omitzero"`
	BuildFinished   time.Time `json:"buildFinished,omitzero"`
	DeploySucceeded time.Time `json:"deploySucceeded,omitzero"`
	// ServedAt is the first 200 with the new content (traffic switched).
	ServedAt time.Time `json:"servedAt,omitzero"`
	// Err is why the sample did not complete; it then counts as failed.
	Err string `json:"error,omitempty"`
}

// Total is push received → traffic switched, or 0 for a failed sample.
func (s Sample) Total() time.Duration {
	if s.Err != "" || s.ServedAt.IsZero() || s.PushAt.IsZero() {
		return 0
	}
	return s.ServedAt.Sub(s.PushAt)
}

// Phases of a sample, each 0 when a bound is missing: queue (push →
// build.started), build (build.started → build finished), deploy (build
// finished → deploy.succeeded) and switch (deploy.succeeded, else build
// finished → served).
func (s Sample) Phases() map[string]time.Duration {
	between := func(a, b time.Time) time.Duration {
		if a.IsZero() || b.IsZero() || b.Before(a) {
			return 0
		}
		return b.Sub(a)
	}
	switchFrom := s.DeploySucceeded
	if switchFrom.IsZero() {
		switchFrom = s.BuildFinished
	}
	return map[string]time.Duration{
		"queue":  between(s.PushAt, s.BuildStarted),
		"build":  between(s.BuildStarted, s.BuildFinished),
		"deploy": between(s.BuildFinished, s.DeploySucceeded),
		"switch": between(switchFrom, s.ServedAt),
	}
}

// PhaseNames is the order phases are reported in.
var PhaseNames = []string{"queue", "build", "deploy", "switch"}

// Event is the part of an API event the bench reads.
type Event struct {
	Type       string         `json:"type"`
	OccurredAt time.Time      `json:"occurredAt"`
	Data       map[string]any `json:"data"`
}

// ApplyEvents fills a sample's event times from the events of its build
// (data.buildId). The earliest event of a type wins (delivery is at least
// once).
func ApplyEvents(s *Sample, events []Event) {
	set := func(dst *time.Time, at time.Time) {
		if dst.IsZero() || at.Before(*dst) {
			*dst = at
		}
	}
	for _, e := range events {
		if id, _ := e.Data["buildId"].(string); id == "" || id != s.BuildID {
			continue
		}
		switch e.Type {
		case "build.started":
			set(&s.BuildStarted, e.OccurredAt)
		case "build.succeeded", "build.failed":
			set(&s.BuildFinished, e.OccurredAt)
		case "deploy.succeeded":
			set(&s.DeploySucceeded, e.OccurredAt)
		}
	}
}

// Percentile is the nearest-rank p-th percentile (0 < p <= 100) of ds, or
// 0 for none.
func Percentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	rank := int(math.Ceil(p / 100 * float64(len(s))))
	rank = min(max(rank, 1), len(s))
	return s[rank-1]
}

// Stat is one fixture and case over its runs. Durations are in seconds in
// JSON.
type Stat struct {
	Fixture string             `json:"fixture"`
	Case    Case               `json:"case"`
	Runs    int                `json:"runs"`
	Failed  int                `json:"failed"`
	P50     Seconds            `json:"p50"`
	P95     Seconds            `json:"p95"`
	Phases  map[string]Seconds `json:"phasesP50"`
}

// Seconds is a duration that marshals as seconds.
type Seconds time.Duration

// MarshalJSON writes seconds with millisecond precision.
func (s Seconds) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf("%.3f", time.Duration(s).Seconds())), nil
}

// UnmarshalJSON reads seconds.
func (s *Seconds) UnmarshalJSON(b []byte) error {
	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	*s = Seconds(time.Duration(f * float64(time.Second)))
	return nil
}

func (s Seconds) String() string {
	if s == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f s", time.Duration(s).Seconds())
}

// Summarize groups samples by fixture and case (in first-seen order) and
// computes p50/p95 of the completed ones.
func Summarize(samples []Sample) []Stat {
	type key struct {
		f string
		c Case
	}
	var order []key
	groups := map[key][]Sample{}
	for _, s := range samples {
		k := key{s.Fixture, s.Case}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], s)
	}
	stats := make([]Stat, 0, len(order))
	for _, k := range order {
		st := Stat{Fixture: k.f, Case: k.c, Phases: map[string]Seconds{}}
		var totals []time.Duration
		phases := map[string][]time.Duration{}
		for _, s := range groups[k] {
			st.Runs++
			if s.Total() == 0 {
				st.Failed++
				continue
			}
			totals = append(totals, s.Total())
			for name, d := range s.Phases() {
				if d > 0 {
					phases[name] = append(phases[name], d)
				}
			}
		}
		st.P50 = Seconds(Percentile(totals, 50))
		st.P95 = Seconds(Percentile(totals, 95))
		for _, name := range PhaseNames {
			st.Phases[name] = Seconds(Percentile(phases[name], 50))
		}
		stats = append(stats, st)
	}
	return stats
}

// Report is what a run writes (results.json and results.md).
type Report struct {
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	// Commit is the Ployd commit benchmarked, when known.
	Commit    string   `json:"commit,omitempty"`
	RunsEach  int      `json:"runsEach"`
	GateLimit Seconds  `json:"gateLimit"`
	GateError string   `json:"gateError,omitempty"`
	Stats     []Stat   `json:"stats"`
	Samples   []Sample `json:"samples"`
}

// Gate fails when the Vite fixture's source-change p50 is over limit, or
// when there is no completed sample to judge.
func Gate(stats []Stat, limit time.Duration) error {
	for _, s := range stats {
		if s.Fixture != GateFixture || s.Case != GateCase {
			continue
		}
		if s.Runs == s.Failed {
			return fmt.Errorf("gate: %s %s: no run completed (%d failed)", GateFixture, GateCase, s.Failed)
		}
		if time.Duration(s.P50) > limit {
			return fmt.Errorf("gate: %s %s p50 %s is over %s", GateFixture, GateCase, s.P50, Seconds(limit))
		}
		return nil
	}
	return fmt.Errorf("gate: %s %s was not measured", GateFixture, GateCase)
}

// Markdown is the results table.
func (r Report) Markdown() string {
	var b strings.Builder
	b.WriteString("## Ployd build speed: push received → traffic switched\n\n")
	if r.Commit != "" {
		fmt.Fprintf(&b, "Commit `%s`, ", r.Commit)
	}
	fmt.Fprintf(&b, "%d runs per case, started %s.\n\n", r.RunsEach, r.StartedAt.UTC().Format(time.RFC3339))
	b.WriteString("| Fixture | Case | Runs | Failed | p50 | p95 | queue p50 | build p50 | deploy p50 | switch p50 |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, s := range r.Stats {
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %s | %s | %s | %s | %s | %s |\n",
			s.Fixture, s.Case, s.Runs, s.Failed, s.P50, s.P95,
			s.Phases["queue"], s.Phases["build"], s.Phases["deploy"], s.Phases["switch"])
	}
	b.WriteString("\n")
	if r.GateError != "" {
		fmt.Fprintf(&b, "**Gate failed**: %s\n", r.GateError)
	} else {
		fmt.Fprintf(&b, "Gate passed: %s %s p50 within %s.\n", GateFixture, GateCase, r.GateLimit)
	}
	var errs []string
	for _, s := range r.Samples {
		if s.Err != "" {
			errs = append(errs, fmt.Sprintf("- %s %s run %d: %s", s.Fixture, s.Case, s.Run, s.Err))
		}
	}
	if len(errs) > 0 {
		b.WriteString("\nFailed samples:\n\n" + strings.Join(errs, "\n") + "\n")
	}
	return b.String()
}
