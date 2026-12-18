// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"net/http"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
)

// TestCommandJobs covers WP-19b on the API side: a command job is created
// (1 h timeout and one retry by default) and edited; "run now" needs a
// server app in production, inserts the running run with the outbox row
// ployd-operator starts its Kubernetes Job from, and a second run while
// one is going is recorded as skipped_overlap with job.run.finished; a
// ployd.toml command job is imported; a finished run shows its output.
func TestCommandJobs(t *testing.T) {
	var store *db.Store
	e := newEnvWith(t, func(c *apiserver.Config) { store = c.Store })
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	p := e.createProject(alice, defaultTeam(t, alice).Id, repo, inst)
	base := "/projects/" + p.Id + "/jobs"

	var j apiv1.Job
	code, b := alice.do("POST", base, apiv1.JobCreate{Name: "backfill", Type: apiv1.Command,
		Command: new("node scripts/backfill.js"), Schedule: new("0 4 * * *"), TimeZone: new("Europe/Berlin")}, &j)
	if code != http.StatusCreated || j.Type != apiv1.Command || *j.Command != "node scripts/backfill.js" ||
		j.TimeoutSeconds != 3600 || j.Retries != 1 || j.Method != nil || j.Path != nil || j.NextRunAt == nil {
		t.Fatalf("create: %d %s", code, b)
	}
	for name, in := range map[string]apiv1.JobCreate{
		"no command":   {Name: "a", Type: apiv1.Command},
		"blank":        {Name: "a", Type: apiv1.Command, Command: new("  ")},
		"with path":    {Name: "a", Type: apiv1.Command, Command: new("x"), Path: new("/x")},
		"http command": {Name: "a", Type: apiv1.Http, Path: new("/x"), Command: new("x")},
		"timeout":      {Name: "a", Type: apiv1.Command, Command: new("x"), TimeoutSeconds: new(90000)},
		"bad cron":     {Name: "a", Type: apiv1.Command, Command: new("x"), Schedule: new("daily")},
	} {
		if code, b := alice.do("POST", base, in, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, b)
		}
	}
	var upd apiv1.Job
	if code, b := alice.do("PATCH", "/jobs/"+j.Id, apiv1.JobUpdate{Command: new("npm run backfill"), Retries: new(0),
		TimeoutSeconds: new(600)}, &upd); code != http.StatusOK || *upd.Command != "npm run backfill" ||
		upd.Retries != 0 || upd.TimeoutSeconds != 600 {
		t.Fatalf("update: %d %s", code, b)
	}
	if code, b := alice.do("PATCH", "/jobs/"+j.Id, apiv1.JobUpdate{Path: new("/x")}, nil); code != http.StatusBadRequest {
		t.Fatalf("path on a command job: %d %s", code, b)
	}

	// No server app in production yet: nothing to run on.
	if code, b := alice.do("POST", "/jobs/"+j.Id+"/runs", nil, nil); code != http.StatusConflict ||
		errCode(b) != "no_production" {
		t.Fatalf("run without production: %d %s", code, b)
	}

	envs, err := store.Environments.ListByProject(e.ctx, p.Id)
	if err != nil || len(envs) == 0 {
		t.Fatalf("environments: %v %v", envs, err)
	}
	rel, err := store.Releases.Create(e.ctx, db.Release{EnvironmentID: envs[0].ID, Source: "deploy", Workload: "node-server",
		ResolvedConfig: map[string]any{"jobs": []any{map[string]any{"name": "migrate", "command": "npm run migrate"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Environments.SetCurrentRelease(e.ctx, envs[0].ID, rel.ID); err != nil {
		t.Fatal(err)
	}

	var run apiv1.JobRun
	if code, b := alice.do("POST", "/jobs/"+j.Id+"/runs", nil, &run); code != http.StatusAccepted ||
		run.Status != "running" || run.Trigger != "manual" || run.TriggeredBy == nil || run.ReleaseId == nil ||
		*run.ReleaseId != rel.ID {
		t.Fatalf("run: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = $1 AND object_id = $2`, jobs.OutboxJobRun, run.Id); n != 1 {
		t.Fatalf("job_run outbox rows: %d", n)
	}
	// Forbid: a second run while the first is going is skipped.
	var again apiv1.JobRun
	if code, b := alice.do("POST", "/jobs/"+j.Id+"/runs", nil, &again); code != http.StatusAccepted ||
		again.Status != "skipped_overlap" || again.Error == nil || again.FinishedAt == nil {
		t.Fatalf("overlapping run: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = $1`, jobs.OutboxJobRun); n != 1 {
		t.Fatalf("job_run outbox rows after the skipped run: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM events WHERE type = 'job.run.finished' AND data->>'runId' = $1
		AND data->>'status' = 'skipped_overlap'`, again.Id); n != 1 {
		t.Fatalf("job.run.finished for the skipped run: %d", n)
	}

	// The operator finishes the run (output kept); the API shows it.
	row, err := store.JobRuns.Get(e.ctx, run.Id)
	if err != nil {
		t.Fatal(err)
	}
	now, exit, tail := time.Now(), 0, "backfilled 3 rows\n"
	row.Status, row.FinishedAt, row.ExitCode, row.LogTail, row.Attempts = "succeeded", &now, &exit, &tail, 1
	if _, err := store.JobRuns.Finish(e.ctx, row); err != nil {
		t.Fatal(err)
	}
	if code, b := alice.do("GET", "/job-runs/"+run.Id, nil, &run); code != http.StatusOK || run.Log == nil ||
		*run.Log != tail || *run.ExitCode != 0 || *run.Attempts != 1 {
		t.Fatalf("finished run: %d %s", code, b)
	}

	// ployd.toml [[jobs]] command = "...": a repo command job.
	if _, err := jobs.ImportRepoJobs(e.ctx, store, p.Id); err != nil {
		t.Fatal(err)
	}
	var list struct{ Items []apiv1.Job }
	if code, b := alice.do("GET", base, nil, &list); code != http.StatusOK || len(list.Items) != 2 {
		t.Fatalf("list: %d %s", code, b)
	}
	var repoJob apiv1.Job
	for _, it := range list.Items {
		if it.Name == "migrate" {
			repoJob = it
		}
	}
	if !*repoJob.DefinedInRepo || repoJob.Type != apiv1.Command || *repoJob.Command != "npm run migrate" ||
		repoJob.TimeoutSeconds != 3600 || repoJob.Retries != 1 || repoJob.Schedule != nil {
		t.Fatalf("repo job: %+v", repoJob)
	}
	if code, b := alice.do("PATCH", "/jobs/"+repoJob.Id, apiv1.JobUpdate{Command: new("rm -rf /")}, nil); code != http.StatusConflict {
		t.Fatalf("edit a repo command job: %d %s", code, b)
	}
}
