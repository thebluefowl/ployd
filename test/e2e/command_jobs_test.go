// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-19b: command jobs on kind (TestCommandJobs), on the express-app
// fixture's production release.
//
//  1. A dashboard command job on "* * * * *" whose run takes 70 s: the
//     CronJob (concurrencyPolicy Forbid) starts the next run only after the
//     previous one ended, so the recorded scheduled runs never overlap; at
//     least two succeed, each with its output ("tick e2e-tick", the job's
//     own env) in the run's log.
//  2. A failing on-demand command job (exit 3): "run now" retries it once
//     (backoffLimit 1, two pods), then records it failed with exit code 3
//     and its output, writes job.run.finished and fires alert.fired.
//  3. A run now while a run of the same job is going is skipped_overlap.
//
// Runs only with PLOYD_E2E_COMMAND_JOBS=1 (CI job e2e-command-jobs).

type e2eCommandRun struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	Trigger    string     `json:"trigger"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	ExitCode   *int       `json:"exitCode"`
	Attempts   *int       `json:"attempts"`
	Log        string     `json:"log"`
	Error      string     `json:"error"`
}

func commandRuns(t *testing.T, api *apiClient, jobID string) []e2eCommandRun {
	t.Helper()
	var list struct {
		Items []e2eCommandRun `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/jobs/"+jobID+"/runs?limit=100", nil, &list)
	return list.Items
}

func commandRun(t *testing.T, api *apiClient, runID string, timeout time.Duration) e2eCommandRun {
	t.Helper()
	var r e2eCommandRun
	waitFor(t, timeout, "run "+runID+" to finish", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/job-runs/"+runID, nil, &r)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("get run: %d %w %s", code, err, b)
		}
		if r.Status == "running" {
			return fmt.Errorf("still running")
		}
		return nil
	})
	return r
}

func TestCommandJobs(t *testing.T) {
	if os.Getenv("PLOYD_E2E_COMMAND_JOBS") != "1" {
		t.Skip("set PLOYD_E2E_COMMAND_JOBS=1 (CI job e2e-command-jobs)")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, serverRepo, serverSlug)
	host := serverSlug + "." + env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	ns := teamNamespace(t, team)
	var lastBuild string
	t.Cleanup(func() {
		if t.Failed() {
			extra := []string{}
			if lastBuild != "" {
				extra = append(extra, api.buildLog(lastBuild))
			}
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "jobs.ployd.dev,cronjobs,jobs.batch,pods", "-o", "wide")
			desc, _ := runE(30*time.Second, "kubectl", "-n", ns, "describe", "jobs.ployd.dev,cronjobs")
			logs, _ := runE(30*time.Second, "kubectl", "-n", namespace, "logs", "deploy/"+release+"-operator", "--tail=300")
			dumpDiagnostics(t, "command-jobs", append(extra, out, desc, logs)...)
		}
	})

	sha := fakePush(t, gh, map[string]any{"repo": serverRepo, "branch": "main"})
	lastBuild = waitForBuild(t, api, p.ID, sha)
	waitForPage(t, edgeClient(t), "https://"+host+"/", fixtures.ExpressAppText)

	create := func(body map[string]any) e2eJob {
		t.Helper()
		var j e2eJob
		api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/projects/"+p.ID+"/jobs", body, &j)
		t.Cleanup(func() { _, _, _ = api.do(http.MethodDelete, "/api/v1/jobs/"+j.ID, nil, nil) })
		return j
	}

	// 1. On schedule, one run at a time.
	tick := create(map[string]any{"name": "e2e-tick", "type": "command", "schedule": "* * * * *", "timeZone": "Europe/Berlin",
		"command": `node -e "console.log('tick ' + process.env.PLOYD_JOB); setTimeout(() => console.log('done'), 70000)"`})
	waitFor(t, probeTimeout, "the CronJob", func() error {
		out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "cronjobs", "-l", "ployd.dev/project="+p.ID,
			"-o", `jsonpath={range .items[*]}{.spec.concurrencyPolicy}/{.spec.timeZone}{"\n"}{end}`)
		if err != nil {
			return fmt.Errorf("%w %s", err, out)
		}
		if !strings.Contains(out, "Forbid/Europe/Berlin") {
			return fmt.Errorf("cronjobs %q", out)
		}
		return nil
	})
	var runs []e2eCommandRun
	waitFor(t, 6*time.Minute, "two scheduled runs", func() error {
		runs = commandRuns(t, api, tick.ID)
		done := 0
		for _, r := range runs {
			if r.Trigger == "schedule" && r.Status == "succeeded" {
				done++
			}
		}
		if done < 2 {
			return fmt.Errorf("%d scheduled runs succeeded of %d", done, len(runs))
		}
		return nil
	})
	sort.Slice(runs, func(i, j int) bool { return runs[i].StartedAt.Before(runs[j].StartedAt) })
	for i, r := range runs {
		if r.Status == "succeeded" && (!strings.Contains(r.Log, "tick e2e-tick") || r.ExitCode == nil || *r.ExitCode != 0) {
			t.Errorf("run %s: exit %v log %q", r.ID, r.ExitCode, r.Log)
		}
		if i == 0 || r.Status == "skipped_overlap" || runs[i-1].Status == "skipped_overlap" || r.Status == "running" {
			continue
		}
		if prev := runs[i-1]; prev.FinishedAt == nil || prev.FinishedAt.After(r.StartedAt) {
			t.Errorf("runs overlap: %+v then %+v", prev, r)
		}
	}
	// 3. Run now while a scheduled run is going: skipped.
	waitFor(t, 2*time.Minute, "a run going", func() error {
		for _, r := range commandRuns(t, api, tick.ID) {
			if r.Status == "running" {
				return nil
			}
		}
		return fmt.Errorf("none running")
	})
	var skipped e2eCommandRun
	api.must(t, http.StatusAccepted, http.MethodPost, "/api/v1/jobs/"+tick.ID+"/runs", nil, &skipped)
	if skipped = commandRun(t, api, skipped.ID, time.Minute); skipped.Status != "skipped_overlap" {
		t.Errorf("run now during a run: %+v", skipped)
	}
	api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/jobs/"+tick.ID, map[string]any{"enabled": false}, nil)

	// 2. A failing job: retried once, then failed with alert.fired.
	fail := create(map[string]any{"name": "e2e-fail", "type": "command",
		"command": `echo "e2e: failing on purpose"; exit 3`})
	var r e2eCommandRun
	api.must(t, http.StatusAccepted, http.MethodPost, "/api/v1/jobs/"+fail.ID+"/runs", nil, &r)
	if r = commandRun(t, api, r.ID, 5*time.Minute); r.Status != "failed" || r.ExitCode == nil || *r.ExitCode != 3 ||
		r.Attempts == nil || *r.Attempts != 2 || !strings.Contains(r.Log, "failing on purpose") {
		t.Fatalf("failing run: %+v", r)
	}
	waitFor(t, time.Minute, "job.run.finished and alert.fired", func() error {
		finished := false
		for _, e := range eventsOf(t, api, p.ID, "job.run.finished") {
			if e.Data["runId"] == r.ID && e.Data["status"] == "failed" {
				finished = true
			}
		}
		fired := false
		for _, e := range eventsOf(t, api, p.ID, "alert.fired") {
			if e.Data["alertRuleId"] == "job-failed:"+fail.ID {
				fired = true
			}
		}
		if !finished || !fired {
			return fmt.Errorf("job.run.finished %v alert.fired %v", finished, fired)
		}
		return nil
	})
}
