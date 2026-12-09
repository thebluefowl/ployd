// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package bench

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func secs(n ...int) []time.Duration {
	out := make([]time.Duration, len(n))
	for i, v := range n {
		out[i] = time.Duration(v) * time.Second
	}
	return out
}

func TestPercentile(t *testing.T) {
	ten := secs(10, 9, 8, 7, 6, 5, 4, 3, 2, 1)
	for _, c := range []struct {
		ds   []time.Duration
		p    float64
		want time.Duration
	}{
		{ten, 50, 5 * time.Second},
		{ten, 95, 10 * time.Second},
		{ten, 90, 9 * time.Second},
		{secs(7), 50, 7 * time.Second},
		{secs(7), 95, 7 * time.Second},
		{secs(1, 2), 50, 1 * time.Second},
		{nil, 50, 0},
	} {
		if got := Percentile(c.ds, c.p); got != c.want {
			t.Errorf("Percentile(%v, %v) = %v, want %v", c.ds, c.p, got, c.want)
		}
	}
	if ten[0] != 10*time.Second {
		t.Error("Percentile sorted its input in place")
	}
}

func sample(f string, c Case, run int, total time.Duration, err string) Sample {
	t0 := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	s := Sample{Fixture: f, Case: c, Run: run, BuildID: fmt.Sprintf("bld_%d", run), PushAt: t0, Err: err}
	if err == "" {
		s.BuildStarted = t0.Add(time.Second)
		s.BuildFinished = t0.Add(total - 3*time.Second)
		s.DeploySucceeded = t0.Add(total - time.Second)
		s.ServedAt = t0.Add(total)
	}
	return s
}

func TestSummarizeAndGate(t *testing.T) {
	var samples []Sample
	for i, d := range []int{12, 14, 30, 13, 15} {
		samples = append(samples, sample(GateFixture, Source, i+1, time.Duration(d)*time.Second, ""))
	}
	samples = append(samples, sample(GateFixture, Source, 6, 0, "build failed"))
	samples = append(samples, sample("next-finmo-shape", Cold, 1, 90*time.Second, ""))
	stats := Summarize(samples)
	if len(stats) != 2 || stats[0].Fixture != GateFixture || stats[1].Case != Cold {
		t.Fatalf("stats %+v", stats)
	}
	s := stats[0]
	if s.Runs != 6 || s.Failed != 1 || time.Duration(s.P50) != 14*time.Second || time.Duration(s.P95) != 30*time.Second {
		t.Errorf("vite stat %+v", s)
	}
	if time.Duration(s.Phases["queue"]) != time.Second || time.Duration(s.Phases["switch"]) != time.Second ||
		time.Duration(s.Phases["deploy"]) != 2*time.Second {
		t.Errorf("phases %v", s.Phases)
	}
	if err := Gate(stats, 20*time.Second); err != nil {
		t.Errorf("gate at 20 s: %v", err)
	}
	if err := Gate(stats, 10*time.Second); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("gate at 10 s: %v, want over", err)
	}
	if err := Gate(stats[1:], 20*time.Second); err == nil || !strings.Contains(err.Error(), "not measured") {
		t.Errorf("gate without the vite stat: %v", err)
	}
	allFailed := Summarize([]Sample{sample(GateFixture, Source, 1, 0, "timeout")})
	if err := Gate(allFailed, 20*time.Second); err == nil || !strings.Contains(err.Error(), "no run completed") {
		t.Errorf("gate with every run failed: %v", err)
	}
}

func TestApplyEvents(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	s := Sample{BuildID: "bld_a", PushAt: t0}
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Second) }
	ApplyEvents(&s, []Event{
		{Type: "build.started", OccurredAt: at(2), Data: map[string]any{"buildId": "bld_a"}},
		{Type: "build.started", OccurredAt: at(1), Data: map[string]any{"buildId": "bld_other"}},
		{Type: "build.succeeded", OccurredAt: at(9), Data: map[string]any{"buildId": "bld_a"}},
		{Type: "deploy.succeeded", OccurredAt: at(11), Data: map[string]any{"buildId": "bld_a", "releaseId": "rel_x"}},
		{Type: "deploy.succeeded", OccurredAt: at(12), Data: map[string]any{"buildId": "bld_a"}}, // redelivered
		{Type: "deploy.succeeded", OccurredAt: at(3), Data: map[string]any{}},
	})
	if !s.BuildStarted.Equal(at(2)) || !s.BuildFinished.Equal(at(9)) || !s.DeploySucceeded.Equal(at(11)) {
		t.Fatalf("sample %+v", s)
	}
	s.ServedAt = at(13)
	p := s.Phases()
	if s.Total() != 13*time.Second || p["queue"] != 2*time.Second || p["build"] != 7*time.Second ||
		p["deploy"] != 2*time.Second || p["switch"] != 2*time.Second {
		t.Errorf("total %v phases %v", s.Total(), p)
	}
	// Without deploy.succeeded (a skipped build), switch runs from the
	// build's end.
	s.DeploySucceeded = time.Time{}
	if p := s.Phases(); p["switch"] != 4*time.Second || p["deploy"] != 0 {
		t.Errorf("phases without deploy %v", p)
	}
}

func TestReportOutputs(t *testing.T) {
	r := Report{
		StartedAt: time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC), Commit: "abc123", RunsEach: 1,
		GateLimit: Seconds(20 * time.Second),
		Samples: []Sample{
			sample(GateFixture, Source, 1, 12500*time.Millisecond, ""),
			sample("nestjs", Lockfile, 1, 0, "build failed: no server workloads yet"),
		},
	}
	r.Stats = Summarize(r.Samples)
	md := r.Markdown()
	for _, want := range []string{
		"| Fixture | Case | Runs | Failed | p50 | p95 |",
		"| vite-react-50k | source-change | 1 | 0 | 12.5 s | 12.5 s |",
		"| nestjs | lockfile-change | 1 | 1 | - | - |",
		"Gate passed",
		"nestjs lockfile-change run 1: build failed",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	r.GateError = "gate: over"
	if !strings.Contains(r.Markdown(), "**Gate failed**: gate: over") {
		t.Error("markdown does not show the gate failure")
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"p50":12.500`)) {
		t.Errorf("JSON p50 not in seconds: %s", b)
	}
	var back Report
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if time.Duration(back.Stats[0].P50) != 12500*time.Millisecond || back.Samples[1].Err == "" {
		t.Errorf("round trip %+v", back.Stats[0])
	}
}

func TestFixtureChanges(t *testing.T) {
	for _, f := range Fixtures() {
		t.Run(f.Name, func(t *testing.T) {
			tree, err := Tree(f)
			if err != nil {
				t.Fatal(err)
			}
			for p := range tree {
				if strings.HasPrefix(p, "node_modules/") || strings.Contains(p, "/node_modules/") ||
					strings.HasPrefix(p, ".next/") || strings.HasPrefix(p, "dist/") {
					t.Errorf("tree holds %s", p)
				}
			}
			if !strings.Contains(string(tree[f.MarkerFile]), f.Name+" marker initial") {
				t.Errorf("%s does not hold the initial marker:\n%s", f.MarkerFile, tree[f.MarkerFile])
			}
			// The marker template writes what the committed file holds.
			if got := f.Marker("initial"); got != string(tree[f.MarkerFile]) {
				t.Errorf("Marker(\"initial\") differs from the committed %s:\n%s\nvs\n%s", f.MarkerFile, got, tree[f.MarkerFile])
			}

			before := map[string]string{}
			for p, b := range tree {
				before[p] = string(b)
			}
			ch, err := Changes(f, Identical, tree, "tok-0", 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(ch) != 1 || string(ch[f.MarkerFile]) != before[f.MarkerFile] {
				t.Errorf("identical changes %v", keys(ch))
			}

			ch, err = Changes(f, Source, tree, "tok-1", 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(ch) != 1 || !strings.Contains(string(ch[f.MarkerFile]), "tok-1") || !strings.Contains(string(tree[f.MarkerFile]), "tok-1") {
				t.Errorf("source changes %v", keys(ch))
			}

			for n := 1; n <= 2; n++ {
				lock := string(tree[f.Lockfile])
				ch, err = Changes(f, Lockfile, tree, fmt.Sprintf("tok-l%d", n), n)
				if err != nil {
					t.Fatal(err)
				}
				if string(ch[f.Lockfile]) == lock {
					t.Errorf("lockfile change %d left %s as it was", n, f.Lockfile)
				}
				if f.PackageJSON != "" {
					for _, p := range []string{f.Lockfile, f.PackageJSON} {
						var v struct {
							Version  string `json:"version"`
							Packages map[string]struct {
								Version string `json:"version"`
							} `json:"packages"`
						}
						if err := json.Unmarshal(ch[p], &v); err != nil {
							t.Fatalf("%s: %v", p, err)
						}
						want := fmt.Sprintf("0.1.%d", n)
						if v.Version != want || (p == f.Lockfile && v.Packages[""].Version != want) {
							t.Errorf("%s version %q / %q, want %s", p, v.Version, v.Packages[""].Version, want)
						}
					}
					// Dependencies are untouched: only the two root fields differ.
					if strings.Count(string(ch[f.Lockfile]), `"version"`) != strings.Count(lock, `"version"`) {
						t.Error("the lockfile lost or gained version fields")
					}
				} else if c := strings.Count(string(ch[f.Lockfile]), "# ployd-bench"); c != 1 {
					t.Errorf("pnpm lockfile has %d bench comments, want 1", c)
				}
			}
			if _, err := Changes(f, Case("nope"), tree, "x", 0); err == nil {
				t.Error("unknown case accepted")
			}
		})
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestViteTreeIs50kLines(t *testing.T) {
	f := Fixtures()[0]
	if f.Name != GateFixture {
		t.Fatalf("first fixture %s", f.Name)
	}
	tree, err := Tree(f)
	if err != nil {
		t.Fatal(err)
	}
	lines := 0
	for p, b := range tree {
		if strings.HasPrefix(p, "src/generated/") {
			lines += bytes.Count(b, []byte("\n"))
		}
	}
	if lines != 50_000 {
		t.Errorf("generated lines %d, want 50000", lines)
	}
}

func TestServes(t *testing.T) {
	site := map[string]string{
		"/":                     `<html><script type="module" src="/assets/index-abc.js"></script></html>`,
		"/assets/index-abc.js":  `const m="vite-react-50k marker tok-9";`,
		"/api/health":           `{"ok":true,"marker":"next-finmo-shape marker tok-3"}`,
		"/assets/other-def.js":  ``,
		"/missing-asset":        `<script src="/assets/gone.js"></script>`,
		"/assets/gone.js?never": ``,
	}
	fetch := func(p string) (int, string, error) {
		b, ok := site[p]
		if !ok {
			return 404, "", nil
		}
		return 200, b, nil
	}
	for _, c := range []struct {
		path, token string
		want, err   bool
	}{
		{"/", "tok-9", true, false},
		{"/", "tok-10", false, false},
		{"/api/health", "tok-3", true, false},
		{"/missing-asset", "tok-9", false, false},
		{"/nowhere", "tok-9", false, true},
	} {
		got, err := Serves(fetch, c.path, c.token)
		if got != c.want || (err != nil) != c.err {
			t.Errorf("Serves(%s, %s) = %v, %v", c.path, c.token, got, err)
		}
	}
	if got := AssetRefs(site["/"]); len(got) != 1 || got[0] != "/assets/index-abc.js" {
		t.Errorf("AssetRefs %v", got)
	}
}
