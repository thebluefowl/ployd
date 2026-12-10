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
)

// WP-19a: HTTP jobs on kind. next-finmo-shape's ployd.toml has ten
// [[jobs]] (one per vercel.json cron); after a push they are listed as
// repo-defined jobs with a Job CR each, "run now" calls the app's cron
// route with the project's CRON_SECRET (the route answers 503 without a
// secret and 401 with a wrong one, so a 200 proves the header), and a
// dashboard job on "* * * * *" runs on schedule, one run at a time.
//
// It needs a Next.js standalone build (WP-18, w6next), so it runs only
// with PLOYD_E2E_JOBS=1 until that lands in the same tree.

const (
	finmoRepo = "acme/next-finmo-shape"
	finmoSlug = "next-finmo-shape"
)

var finmoJobs = []string{"data-quality", "missing-info", "notes-poll", "priority-digest", "refresh",
	"reminders", "results-monthly", "results-weekly", "scores-sync", "weekly-nudge"}

type e2eJob struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Schedule      string `json:"schedule"`
	DefinedInRepo bool   `json:"definedInRepo"`
	Enabled       bool   `json:"enabled"`
}

type e2eRun struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	Trigger    string     `json:"trigger"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	HTTPStatus *int       `json:"httpStatus"`
	Error      string     `json:"error"`
	Excerpt    string     `json:"responseExcerpt"`
}

func TestHTTPJobs(t *testing.T) {
	if os.Getenv("PLOYD_E2E_JOBS") != "1" {
		t.Skip("set PLOYD_E2E_JOBS=1 (needs Next.js standalone builds)")
	}
	installChart(t)
	api := e2eAPI(t)
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	team := firstTeam(t, api)
	p := ensureProject(t, api, gh, team, finmoRepo, finmoSlug)
	ns := teamNamespace(t, team)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := runE(30*time.Second, "kubectl", "-n", ns, "get", "jobs.ployd.dev,deploy,pods", "-o", "wide")
			logs, _ := runE(30*time.Second, "kubectl", "-n", namespace, "logs", "deploy/"+release+"-api", "--tail=300")
			dumpDiagnostics(t, "http-jobs", out, logs)
		}
	})

	sha := fakePush(t, gh, map[string]any{"repo": finmoRepo, "branch": "main"})
	waitForBuild(t, api, p.ID, sha)

	// 1. The ten repo jobs, and a Job CR for each.
	byName := map[string]e2eJob{}
	waitFor(t, 3*time.Minute, "the ten repo jobs", func() error {
		var list struct {
			Items []e2eJob `json:"items"`
		}
		code, b, err := api.do(http.MethodGet, "/api/v1/projects/"+p.ID+"/jobs?limit=100", nil, &list)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("list jobs: %d %w %s", code, err, b)
		}
		byName = map[string]e2eJob{}
		var names []string
		for _, j := range list.Items {
			if j.DefinedInRepo {
				byName[j.Name] = j
				names = append(names, j.Name)
			}
		}
		sort.Strings(names)
		if strings.Join(names, ",") != strings.Join(finmoJobs, ",") {
			return fmt.Errorf("repo jobs %v", names)
		}
		return nil
	})
	for _, j := range byName {
		if j.Type != "http" || !j.Enabled || j.Schedule == "" {
			t.Errorf("job %s: %+v", j.Name, j)
		}
	}
	waitFor(t, probeTimeout, "ten Job CRs", func() error {
		out, err := runE(30*time.Second, "kubectl", "-n", ns, "get", "jobs.ployd.dev",
			"-l", "ployd.dev/project="+p.ID, "-o", "name")
		if err != nil {
			return fmt.Errorf("%w %s", err, out)
		}
		if n := len(strings.Fields(out)); n < len(finmoJobs) {
			return fmt.Errorf("%d Job CRs", n)
		}
		return nil
	})

	// 2. Run now. The import made CRON_SECRET at build time; if the rollout
	// was already under way without it the app answers 503, and one more
	// deploy gives the pods the secret.
	refresh := byName["refresh"]
	redeployed := false
	waitFor(t, buildTimeout+2*time.Minute, "refresh to run with the cron secret", func() error {
		r := runNow(t, api, refresh.ID)
		if r.Status == "succeeded" && r.HTTPStatus != nil && *r.HTTPStatus == http.StatusOK {
			if !strings.Contains(r.Excerpt, `"job":"refresh"`) {
				return fmt.Errorf("unexpected body %q", r.Excerpt)
			}
			return nil
		}
		if r.HTTPStatus != nil && *r.HTTPStatus == http.StatusServiceUnavailable && !redeployed {
			redeployed = true
			var b build
			api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/projects/"+p.ID+"/builds", map[string]any{"branch": "main"}, &b)
			t.Logf("redeploying (build %s) so the pods get CRON_SECRET", b.ID)
		}
		return fmt.Errorf("run %s: %s http %v %s", r.ID, r.Status, r.HTTPStatus, r.Error)
	})

	// 3. A dashboard job every minute: at least two scheduled runs, each
	// finished before the next started.
	var short e2eJob
	api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/projects/"+p.ID+"/jobs", map[string]any{
		"name": "e2e-every-minute", "type": "http", "schedule": "* * * * *", "path": "/api/cron/notes-poll",
	}, &short)
	t.Cleanup(func() { _, _, _ = api.do(http.MethodDelete, "/api/v1/jobs/"+short.ID, nil, nil) })
	var runs []e2eRun
	waitFor(t, 4*time.Minute, "two scheduled runs", func() error {
		runs = jobRuns(t, api, short.ID)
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
	for i := 1; i < len(runs); i++ {
		prev, cur := runs[i-1], runs[i]
		if prev.Status == "skipped_overlap" || cur.Status == "skipped_overlap" {
			continue
		}
		if prev.FinishedAt == nil || prev.FinishedAt.After(cur.StartedAt) {
			t.Errorf("runs overlap: %+v then %+v", prev, cur)
		}
	}
}

func runNow(t *testing.T, api *apiClient, jobID string) e2eRun {
	t.Helper()
	var r e2eRun
	api.must(t, http.StatusAccepted, http.MethodPost, "/api/v1/jobs/"+jobID+"/runs", nil, &r)
	waitFor(t, 3*time.Minute, "run "+r.ID+" to finish", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/job-runs/"+r.ID, nil, &r)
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

func jobRuns(t *testing.T, api *apiClient, jobID string) []e2eRun {
	t.Helper()
	var list struct {
		Items []e2eRun `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/jobs/"+jobID+"/runs?limit=100", nil, &list)
	return list.Items
}
