// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

// WP-19b: command jobs against a real API server. envtest runs no CronJob
// or Job controller and no kubelet, so the test plays them: it creates the
// Jobs a CronJob would, writes their status and hands the operator their
// output (preLogs).
package operator_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/operator"
)

// deployServer seeds a node-server release and plays its rollout until
// production serves it.
func deployServer(t *testing.T, s seeded, img string) db.Release {
	t.Helper()
	rel := seedServerRelease(t, s, s.env.ID, img, nil)
	eventually(t, "Deployment of "+img, func() error {
		dep, err := getDeployment(s.ns(), operator.CRName(s.env.ID))
		if err != nil {
			return err
		}
		if dep.Spec.Template.Labels[v1alpha1.LabelRelease] != rel.ID {
			return fmt.Errorf("template release %q", dep.Spec.Template.Labels[v1alpha1.LabelRelease])
		}
		rolledOut(t, dep)
		return nil
	})
	eventually(t, "deployed", func() error {
		if _, deployed, _ := envState(t, s.env.ID); deployed == nil || *deployed != rel.ID {
			return fmt.Errorf("deployed %v", deployed)
		}
		return nil
	})
	return rel
}

func cronJobOf(s seeded, job db.Job) (*batchv1.CronJob, error) {
	var cj batchv1.CronJob
	err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: s.ns(), Name: operator.CRName(job.ID)}, &cj)
	return &cj, err
}

// cronTick plays the CronJob controller: a Job from the template, owned by
// the CronJob.
func cronTick(t *testing.T, cj *batchv1.CronJob, n int) *batchv1.Job {
	t.Helper()
	tm := cj.Spec.JobTemplate
	tr := true
	j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: cj.Namespace, Name: fmt.Sprintf("%s-%d", cj.Name, n),
		Labels: tm.Labels, Annotations: tm.Annotations,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: cj.Name, UID: cj.UID,
			Controller: &tr}}}, Spec: tm.Spec}
	if err := k8sClient.Create(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	return j
}

func runOfKube(t *testing.T, j *batchv1.Job) db.JobRun {
	t.Helper()
	var run db.JobRun
	eventually(t, "run of "+j.Name, func() error {
		var id string
		if err := store.Pool.QueryRow(context.Background(), `SELECT id FROM job_runs WHERE kube_job_uid = $1`,
			string(j.UID)).Scan(&id); err != nil {
			return err
		}
		var err error
		run, err = store.JobRuns.Get(context.Background(), id)
		return err
	})
	return run
}

func runEnded(t *testing.T, id string) db.JobRun {
	t.Helper()
	var run db.JobRun
	eventually(t, "run "+id+" ended", func() error {
		var err error
		if run, err = store.JobRuns.Get(context.Background(), id); err != nil {
			return err
		}
		if run.Status == jobs.StatusRunning {
			return fmt.Errorf("still running")
		}
		return nil
	})
	return run
}

// waitEvents waits for n events of typ on the project and returns them: a
// run is saved finished before its events are written, so they can trail
// runEnded.
func waitEvents(t *testing.T, projectID, typ string, n int) []db.Event {
	t.Helper()
	var evs []db.Event
	eventually(t, fmt.Sprintf("%d %s events", n, typ), func() error {
		if evs = jobEvents(t, projectID, typ); len(evs) != n {
			return fmt.Errorf("have %d", len(evs))
		}
		return nil
	})
	return evs
}

func jobEvents(t *testing.T, projectID, typ string) []db.Event {
	t.Helper()
	var evs []db.Event
	rows, err := store.Pool.Query(context.Background(), `SELECT id FROM events WHERE project_id = $1 AND type = $2 ORDER BY seq`,
		projectID, typ)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		e, err := store.Events.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		validateEvent(t, e)
		evs = append(evs, e)
	}
	return evs
}

// A scheduled command job becomes a CronJob on the production image (time
// zone, Forbid, 1 h deadline, one retry, the production runtime env,
// restricted); each Job it starts is a run in job_runs; one that starts
// while another is going is skipped_overlap and stopped; a failing run
// (retried once) records its exit code, attempts and output and fires
// alert.fired; a run now gets a Job of its own and its success resolves
// the alert; pausing suspends the CronJob; a new production release moves
// the CronJob to its image.
func TestCommandJobRuns(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "cmdjobs")
	rel := deployServer(t, s, image(21))

	sched := "*/5 * * * *"
	var job db.Job
	if err := store.WithTx(ctx, func(r *db.Repos) (err error) {
		if job, err = r.Jobs.Create(ctx, db.Job{ProjectID: s.prj.ID, Name: "backfill", Type: "command", Schedule: &sched,
			TimeZone: "Europe/Berlin", Command: new("node scripts/backfill.js"), TimeoutSeconds: 3600, Retries: 1,
			Enabled: true}); err != nil {
			return err
		}
		_, err = r.Outbox.Enqueue(ctx, "job", job.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	var cj *batchv1.CronJob
	eventually(t, "CronJob", func() error {
		var err error
		if cj, err = cronJobOf(s, job); err != nil {
			return err
		}
		if cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image != image(21) {
			return fmt.Errorf("image %s", cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image)
		}
		return nil
	})
	sp := cj.Spec
	js := sp.JobTemplate.Spec
	c := js.Template.Spec.Containers[0]
	switch {
	case sp.Schedule != sched || sp.TimeZone == nil || *sp.TimeZone != "Europe/Berlin":
		t.Fatalf("schedule %q %v", sp.Schedule, sp.TimeZone)
	case sp.ConcurrencyPolicy != batchv1.ForbidConcurrent || *sp.Suspend:
		t.Fatalf("concurrency %s suspend %v", sp.ConcurrencyPolicy, *sp.Suspend)
	case *js.ActiveDeadlineSeconds != 3600 || *js.BackoffLimit != 1:
		t.Fatalf("deadline %d backoff %d", *js.ActiveDeadlineSeconds, *js.BackoffLimit)
	case strings.Join(c.Command, " ") != "sh -c node scripts/backfill.js":
		t.Fatalf("command %q", c.Command)
	case len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != operator.CRName(s.env.ID)+operator.EnvSecretSuffix:
		t.Fatalf("env %+v", c.EnvFrom)
	case len(cj.OwnerReferences) != 1 || cj.OwnerReferences[0].Kind != "Job":
		t.Fatalf("owner %+v", cj.OwnerReferences)
	}
	if _, ok := js.Template.Labels[v1alpha1.LabelEnvironment]; ok {
		t.Fatal("the job's pods carry the environment label: the app Service would select them")
	}
	admitted(t, s.ns(), "the command job's pod", js.Template.Spec) // restricted PSA
	eventually(t, "Job CR ready", func() error {
		var cr v1alpha1.Job
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: operator.CRName(job.ID)}, &cr); err != nil {
			return err
		}
		if c := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.ConditionReady); c == nil || c.Reason != "Scheduled" {
			return fmt.Errorf("ready %+v", c)
		}
		return nil
	})

	// The schedule fires: a run, recorded once.
	first := cronTick(t, cj, 1)
	run1 := runOfKube(t, first)
	if run1.Trigger != jobs.TriggerSchedule || run1.Status != jobs.StatusRunning || run1.ReleaseID == nil ||
		*run1.ReleaseID != rel.ID {
		t.Fatalf("scheduled run %+v", run1)
	}
	// A second Job while the first is going: skipped and stopped.
	second := cronTick(t, cj, 2)
	run2 := runEnded(t, runOfKube(t, second).ID)
	if run2.Status != jobs.StatusSkippedOverlap {
		t.Fatalf("overlapping run %+v", run2)
	}
	eventually(t, "overlapping Job stopped", func() error {
		var j batchv1.Job
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: second.Name}, &j)
		if apierrors.IsNotFound(err) || (err == nil && j.DeletionTimestamp != nil) {
			return nil
		}
		return fmt.Errorf("still there: %w", err)
	})

	// The first run fails after its retry.
	preLogs.set(s.ns(), first.Name, "migrating\nError: connection refused\n", 1)
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: first.Name}, first); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	start := metav1.NewTime(now.Add(-time.Minute))
	first.Status = batchv1.JobStatus{StartTime: &start, Failed: 2, Conditions: []batchv1.JobCondition{
		{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", LastTransitionTime: now},
		{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", LastTransitionTime: now}}}
	if err := k8sClient.Status().Update(ctx, first); err != nil {
		t.Fatal(err)
	}
	run1 = runEnded(t, run1.ID)
	if run1.Status != jobs.StatusFailed || run1.ExitCode == nil || *run1.ExitCode != 1 || run1.Error == nil ||
		!strings.Contains(*run1.Error, "connection refused") || run1.LogTail == nil ||
		!strings.Contains(*run1.LogTail, "migrating") || run1.LogKey == nil || *run1.LogKey != operator.JobLogKey(run1.ID) ||
		run1.Attempts != 2 {
		t.Fatalf("failed run %+v", run1)
	}
	if out, ok := preStore.get(operator.JobLogKey(run1.ID)); !ok || !strings.Contains(string(out), "connection refused") {
		t.Fatalf("stored output %q", out)
	}
	fired := waitEvents(t, s.prj.ID, "alert.fired", 1)
	if fired[0].Data["alertRuleId"] != "job-failed:"+job.ID {
		t.Fatalf("alert.fired %+v", fired)
	}
	finished := waitEvents(t, s.prj.ID, "job.run.finished", 2)
	if finished[1].Data["status"] != "failed" || finished[1].Data["exitCode"] != float64(1) {
		t.Fatalf("job.run.finished %+v", finished)
	}

	// Run now (what ployd-api writes): a Job of its own; it succeeds.
	var run3 db.JobRun
	if err := store.WithTx(ctx, func(r *db.Repos) (err error) {
		if run3, err = r.JobRuns.Create(ctx, db.JobRun{JobID: job.ID, Trigger: jobs.TriggerManual}); err != nil {
			return err
		}
		_, err = r.Outbox.Enqueue(ctx, jobs.OutboxJobRun, run3.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var manual batchv1.Job
	eventually(t, "run-now Job", func() error {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: operator.CRName(run3.ID)}, &manual)
	})
	if manual.Labels[operator.LabelJobRun] != run3.ID || len(manual.OwnerReferences) != 1 ||
		manual.OwnerReferences[0].Kind != "Job" {
		t.Fatalf("run-now Job %+v", manual.ObjectMeta)
	}
	preLogs.set(s.ns(), manual.Name, "done\n", 0)
	finishJob(t, &manual, true, "")
	run3 = runEnded(t, run3.ID)
	if run3.Status != jobs.StatusSucceeded || run3.KubeJobUID == nil || *run3.KubeJobUID != string(manual.UID) ||
		run3.Attempts != 1 || *run3.ExitCode != 0 {
		t.Fatalf("run-now %+v", run3)
	}
	waitEvents(t, s.prj.ID, "alert.resolved", 1)

	// Paused: the CronJob is suspended.
	job.Enabled = false
	if err := store.WithTx(ctx, func(r *db.Repos) error {
		if _, err := r.Jobs.Update(ctx, job); err != nil {
			return err
		}
		_, err := r.Outbox.Enqueue(ctx, "job", job.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "suspended", func() error {
		cj, err := cronJobOf(s, job)
		if err != nil {
			return err
		}
		if !*cj.Spec.Suspend {
			return fmt.Errorf("not suspended")
		}
		return nil
	})

	// Production moves on: the CronJob follows its image.
	deployServer(t, s, image(22))
	eventually(t, "CronJob on the new image", func() error {
		cj, err := cronJobOf(s, job)
		if err != nil {
			return err
		}
		if img := cj.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Image; img != image(22) {
			return fmt.Errorf("image %s", img)
		}
		return nil
	})
}

// A run now of a command job whose project serves no server app fails at
// once (and alerts); an on-demand job has no CronJob.
func TestCommandJobWithoutServerApp(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "cmdjobs-spa")
	var job db.Job
	var run db.JobRun
	if err := store.WithTx(ctx, func(r *db.Repos) (err error) {
		if job, err = r.Jobs.Create(ctx, db.Job{ProjectID: s.prj.ID, Name: "migrate", Type: "command",
			Command: new("npm run migrate"), TimeoutSeconds: 3600, Retries: 1, Enabled: true}); err != nil {
			return err
		}
		if _, err = r.Outbox.Enqueue(ctx, "job", job.ID); err != nil {
			return err
		}
		if run, err = r.JobRuns.Create(ctx, db.JobRun{JobID: job.ID, Trigger: jobs.TriggerManual}); err != nil {
			return err
		}
		_, err = r.Outbox.Enqueue(ctx, jobs.OutboxJobRun, run.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	run = runEnded(t, run.ID)
	if run.Status != jobs.StatusFailed || run.Error == nil || !strings.Contains(*run.Error, "nothing is deployed") {
		t.Fatalf("run %+v", run)
	}
	waitEvents(t, s.prj.ID, "alert.fired", 1)
	eventually(t, "Job CR not ready", func() error {
		var cr v1alpha1.Job
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: operator.CRName(job.ID)}, &cr); err != nil {
			return err
		}
		if c := meta.FindStatusCondition(cr.Status.Conditions, v1alpha1.ConditionReady); c == nil || c.Reason != "NotDeployed" {
			return fmt.Errorf("ready %+v", c)
		}
		return nil
	})
	if _, err := cronJobOf(s, job); !apierrors.IsNotFound(err) {
		t.Fatalf("CronJob: %v", err)
	}
}
