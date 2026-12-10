// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type stub struct {
	name string
	res  Result
	slow bool
}

func (s stub) Name() string  { return s.name }
func (s stub) Title() string { return "Stub " + s.name }
func (s stub) Run(ctx context.Context) Result {
	if s.name == "panics" {
		panic("boom")
	}
	if s.slow {
		<-ctx.Done()
		return fail("timed out: " + ctx.Err().Error())
	}
	return s.res
}

func TestRunnerVerdicts(t *testing.T) {
	ok, w, f := stub{name: "a", res: pass("fine")}, stub{name: "b", res: warn("meh", "detail")}, stub{name: "c", res: fail("bad")}
	for _, tc := range []struct {
		name   string
		checks []Check
		skip   []string
		strict bool
		want   Status
	}{
		{"all pass", []Check{ok}, nil, false, Pass},
		{"warning", []Check{ok, w}, nil, false, Warn},
		{"strict warning fails", []Check{ok, w}, nil, true, Fail},
		{"failure", []Check{ok, w, f}, nil, false, Fail},
		{"failure skipped", []Check{ok, f}, []string{"c"}, false, Pass},
		{"no status is a failure", []Check{stub{name: "d"}}, nil, false, Fail},
		{"panic is a failure", []Check{stub{name: "panics"}}, nil, false, Fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var progress bytes.Buffer
			rep := (&Runner{Checks: tc.checks, Skip: tc.skip, Strict: tc.strict, Progress: &progress}).Run(context.Background())
			if rep.Status != tc.want {
				t.Fatalf("status %s, want %s\n%s", rep.Status, tc.want, rep.Text())
			}
			if rep.OK() != (tc.want != Fail) {
				t.Error("OK disagrees with status")
			}
			// Every check is printed, by title, as it finishes and in the report.
			for _, c := range tc.checks {
				if !strings.Contains(progress.String(), c.Title()) || !strings.Contains(rep.Text(), c.Title()) {
					t.Errorf("%s not printed:\n%s", c.Name(), rep.Text())
				}
			}
		})
	}
}

func TestRunnerTimeout(t *testing.T) {
	rep := (&Runner{Checks: []Check{stub{name: "slow", slow: true}}, Timeout: 20 * time.Millisecond}).Run(context.Background())
	if rep.Status != Fail || !strings.Contains(rep.Results[0].Message, "deadline") {
		t.Fatalf("%+v", rep.Results)
	}
}

func TestReportText(t *testing.T) {
	rep := (&Runner{Checks: []Check{stub{name: "a", res: pass("fine")}, stub{name: "b", res: warn("meh", "first", "second")}}, Strict: true}).Run(context.Background())
	txt := rep.Text()
	for _, want := range []string{"PASS  Stub a", "WARN  Stub b", "- first", "Result: FAILED (1 passed, 1 warnings, 0 failed, 0 skipped)", "preflight.strict is on", "preflight.skip"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in\n%s", want, txt)
		}
	}
}

func TestSaveReport(t *testing.T) {
	cs := fake.NewClientset()
	ctx := context.Background()
	first := (&Runner{Checks: []Check{stub{name: "a", res: fail("bad")}}}).Run(ctx)
	if err := SaveReport(ctx, cs, "ployd-system", ConfigMapName, first); err != nil {
		t.Fatal(err)
	}
	second := (&Runner{Checks: []Check{stub{name: "a", res: pass("good")}}}).Run(ctx)
	if err := SaveReport(ctx, cs, "ployd-system", ConfigMapName, second); err != nil {
		t.Fatal(err)
	}
	cm, err := cs.CoreV1().ConfigMaps("ployd-system").Get(ctx, ConfigMapName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Data[KeyStatus] != "pass" || !strings.Contains(cm.Data[KeyText], "PASSED") {
		t.Errorf("configmap %v", cm.Data)
	}
	var back Report
	if err := json.Unmarshal([]byte(cm.Data[KeyJSON]), &back); err != nil || back.Results[0].Name != "a" || back.Results[0].Title != "Stub a" {
		t.Errorf("report.json: %v %+v", err, back)
	}
	if cm.Labels["app.kubernetes.io/component"] != "preflight" {
		t.Errorf("labels %v", cm.Labels)
	}
}
