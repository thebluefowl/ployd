// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/build/logs"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// Command jobs (WP-19b, main.md Jobs). A Job CR of type command runs its
// command with /bin/sh -c on the image of the project's production release
// (the one deployed), with the production environment's runtime env (the
// Secret its pods get), in the team namespace:
//
//   - scheduled: a CronJob named after the Job CR (schedule, timeZone,
//     concurrencyPolicy Forbid, suspended while the job is paused), owned by
//     the Job CR and re-rendered when production moves to another release;
//   - run now: ployd-api inserts the run as running with an outbox row of
//     kind "job_run"; the operator starts one Job for it (named after the
//     run), unless another run of the job is still going (skipped_overlap).
//
// Each Kubernetes Job is one run: activeDeadlineSeconds is the job's
// timeout (default 1 h) and backoffLimit its retries (default 1). The
// JobRun controller records it in job_runs (a scheduled Job's row is made
// when it is first seen, keyed by the Job's UID), and when it ends stores
// the output like the pre-deploy command (object storage,
// logs/job-<run-id>.txt, runtime env values masked; the end in
// job_runs.log_tail) and writes job.run.finished, plus alert.fired when the
// job starts failing (jobs.Emit, shared with HTTP jobs). Pods carry no
// ployd.dev/environment label, so the app Service never sends them traffic.
//
// How a command job runs is a choice point (JobRunner, picked per job by
// CommandJobConfig.RunnerFor): PodJobRunner here; WP-21 adds one that
// execs into the live app pod for SQLite apps (Features.SQLite): the same
// Job, CronJob and run recording, with a container that only runs the
// command there (jobTemplate).

// Command job names and defaults.
const (
	// ComponentJob is LabelComponent's value on a command job's Kubernetes
	// Jobs and pods.
	ComponentJob = "job"
	// LabelJobRun on a "run now" Job: its run ID.
	LabelJobRun = "ployd.dev/job-run"
	// AnnotationJobRecorded on a Kubernetes Job: its run was recorded
	// (the value is the run's status).
	AnnotationJobRecorded = "ployd.dev/job-run-recorded"
	// AnnotationEnvSecret on a Kubernetes Job: the Secret its pods read,
	// whose values are masked in the stored output.
	AnnotationEnvSecret = "ployd.dev/env-secret" //nolint:gosec // an annotation name, not a credential
	// JobContainer is a command job's container.
	JobContainer = "job"
	// jobTTL is how long a finished Job stays (its run is recorded long
	// before).
	jobTTL = 24 * 60 * 60
	// jobHistory is how many finished Jobs a CronJob keeps of each kind.
	jobHistory = 3
	// jobStartingDeadline: a schedule missed by more than this (the
	// control plane was down) is not run late.
	jobStartingDeadline = 300
)

// JobLogKey is where a command job run's output is stored.
func JobLogKey(runID string) string { return "logs/job-" + runID + ".txt" }

// CommandJobConfig configures command jobs.
type CommandJobConfig struct {
	// SQLiteExecImage is ployd-operator's own image: a SQLite app's job
	// runs it as `sqlite-guard exec`, which runs the command in the live
	// app pod (the one pod that may write the database).
	SQLiteExecImage string
	// PodLogs reads a run's output; nil reads the pods' logs from the
	// manager's API server.
	PodLogs PodLogs
	// Logs stores the whole output; nil falls back to PreDeploy.Logs (the
	// same object storage), and with neither only the end is kept.
	Logs LogStore
	// MaxLogBytes bounds the output read (default 4 MiB).
	MaxLogBytes int64
	// RunnerFor picks how a job runs; nil (or a nil answer) is
	// PodJobRunner. WP-21 returns an exec runner for SQLite apps.
	RunnerFor func(in JobInput) JobRunner
}

// JobInput is a command job with what it runs on.
type JobInput struct {
	// Job is the Job CR (its spec is the job's definition).
	Job *v1alpha1.Job
	// Name is the job's name in its project.
	Name      string
	TeamID    string
	ProjectID string
	// EnvironmentID is the production environment; Release its deployed
	// release (a node-server one, with an image).
	EnvironmentID string
	Release       ReleaseRow
	// ReleaseCR is the Release CR, when it is there (features).
	ReleaseCR *v1alpha1.Release
	// EnvSecret is the production environment's runtime env Secret.
	EnvSecret string
	MemoryMiB int32
	Features  workload.Features
	// ExecImage is set for a SQLite app: the image of the container that
	// runs the command in the app pod.
	ExecImage string
}

// JobRunner runs command jobs. Schedule keeps a job's schedule in the
// cluster in step with in (and removes it for a job with no schedule);
// RunNow starts run (already recorded as running) at once.
type JobRunner interface {
	Schedule(ctx context.Context, in JobInput) error
	RunNow(ctx context.Context, in JobInput, run db.JobRun) error
}

// CommandJobs renders, starts and records command jobs.
type CommandJobs struct {
	Client client.Client
	Reader client.Reader
	Store  *Store
	Config CommandJobConfig
	// FeaturesOf: WorkloadConfig.FeaturesOf.
	FeaturesOf func(*v1alpha1.Release) workload.Features
	// Projector makes sure a job's CR exists before a run of it starts.
	Projector *Projector
	Now       func() time.Time
}

func (c *CommandJobs) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *CommandJobs) runner(in JobInput) JobRunner {
	if c.Config.RunnerFor != nil {
		if r := c.Config.RunnerFor(in); r != nil {
			return r
		}
	}
	return &PodJobRunner{Client: c.Client, Reader: c.Reader, Store: c.Store}
}

// errNoProduction is why a command job cannot run: Reason and Message go
// on the Job CR's Ready condition (and a run-now fails with Message).
type errNoProduction struct{ Reason, Message string }

func (e *errNoProduction) Error() string { return e.Message }

// input gathers what job cr runs on.
func (c *CommandJobs) input(ctx context.Context, cr *v1alpha1.Job) (JobInput, error) {
	row, err := c.Store.Job(ctx, cr.Spec.ID)
	if err != nil {
		return JobInput{}, err
	}
	prj, err := c.Store.Project(ctx, row.ProjectID)
	if err != nil {
		return JobInput{}, err
	}
	in := JobInput{Job: cr, Name: row.Name, TeamID: prj.TeamID, ProjectID: prj.ID, MemoryMiB: prj.RuntimeMemoryMiB}
	if deref(prj.Database) == "sqlite" {
		in.Features.SQLite, in.ExecImage = true, c.Config.SQLiteExecImage
	}
	env, err := get[EnvironmentRow](ctx, c.Store.DB.Pool, envSelect+` WHERE e.project_id = $1 AND e.kind = 'production'`, prj.ID)
	if errors.Is(err, ErrNotFound) {
		return in, &errNoProduction{"NoProduction", "the project has no production environment"}
	}
	if err != nil {
		return in, err
	}
	in.EnvironmentID = env.ID
	if env.DeployedReleaseID == nil {
		return in, &errNoProduction{"NotDeployed", "nothing is deployed to production yet"}
	}
	if in.Release, err = c.Store.Release(ctx, *env.DeployedReleaseID); err != nil {
		return in, err
	}
	if in.Release.Workload != string(v1alpha1.WorkloadNodeServer) || in.Release.ImageRef == nil || *in.Release.ImageRef == "" {
		return in, &errNoProduction{"NoImage", "production serves a " + in.Release.Workload +
			" release: a command job needs a server app's image to run on"}
	}
	in.EnvSecret = CRName(env.ID) + EnvSecretSuffix
	var rel v1alpha1.Release
	err = c.Client.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: CRName(in.Release.ID)}, &rel)
	if err == nil {
		in.ReleaseCR = &rel
		if c.FeaturesOf != nil {
			sqlite := in.Features.SQLite
			in.Features = c.FeaturesOf(&rel)
			in.Features.SQLite = in.Features.SQLite || sqlite
		}
	} else if !apierrors.IsNotFound(err) {
		return in, err
	}
	return in, nil
}

// Reconcile implements reconcile.Reconciler for Job CRs: a command job's
// schedule follows its CR and the production release.
func (c *CommandJobs) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cr v1alpha1.Job
	if err := c.Client.Get(ctx, req.NamespacedName, &cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err) // its CronJob and Jobs go with it
	}
	if cr.Spec.Type != v1alpha1.JobCommand || cr.Spec.Command == nil || paused(cr.Annotations) || cr.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	in, err := c.input(ctx, &cr)
	var np *errNoProduction
	switch {
	case errors.As(err, &np):
		if err := c.unschedule(ctx, &cr); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, setReady(ctx, c.Client, &cr, &cr.Status.Conditions, nil, metav1.ConditionFalse, np.Reason, np.Message)
	case errors.Is(err, ErrNotFound):
		return ctrl.Result{}, nil // the row went; the outbox deletes the CR
	case err != nil:
		return ctrl.Result{}, err
	}
	if err := c.runner(in).Schedule(ctx, in); err != nil {
		return ctrl.Result{}, err
	}
	reason, msg := "OnDemand", "runs on "+*in.Release.ImageRef+" when started"
	switch {
	case cr.Spec.Schedule != "" && cr.Spec.Suspend:
		reason, msg = "Suspended", "paused; runs on "+*in.Release.ImageRef
	case cr.Spec.Schedule != "":
		reason, msg = "Scheduled", "runs on "+*in.Release.ImageRef
	}
	return ctrl.Result{}, setReady(ctx, c.Client, &cr, &cr.Status.Conditions, nil, metav1.ConditionTrue, reason, msg)
}

func (c *CommandJobs) unschedule(ctx context.Context, cr *v1alpha1.Job) error {
	cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Namespace: cr.Namespace, Name: cr.Name}}
	return client.IgnoreNotFound(c.Client.Delete(ctx, cj))
}

// ApplyRun starts a "run now" (outbox kind job_run): the run ployd-api
// recorded as running gets its Kubernetes Job. A run that cannot start
// (no production server app) is recorded as failed.
func (c *CommandJobs) ApplyRun(ctx context.Context, runID string) error {
	run, err := c.Store.DB.JobRuns.Get(ctx, runID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if run.Status != jobs.StatusRunning || run.KubeJobUID != nil {
		return nil
	}
	job, err := c.Store.DB.Jobs.Get(ctx, run.JobID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Type != string(v1alpha1.JobCommand) {
		return c.fail(ctx, job, run, "", "not a command job")
	}
	if err := c.Projector.ApplyJob(ctx, job.ID); err != nil {
		return err
	}
	prj, err := c.Store.Project(ctx, job.ProjectID)
	if err != nil {
		return err
	}
	var cr v1alpha1.Job
	if err := c.Client.Get(ctx, types.NamespacedName{Namespace: prj.Namespace, Name: CRName(job.ID)}, &cr); err != nil {
		return err
	}
	in, err := c.input(ctx, &cr)
	var np *errNoProduction
	if errors.As(err, &np) {
		return c.fail(ctx, job, run, in.EnvironmentID, np.Message)
	}
	if err != nil {
		return err
	}
	return c.runner(in).RunNow(ctx, in, run)
}

// fail finishes a run that never started.
func (c *CommandJobs) fail(ctx context.Context, job db.Job, run db.JobRun, envID, msg string) error {
	now, zero := c.now(), int64(0)
	run.Status, run.FinishedAt, run.DurationMs, run.Error = jobs.StatusFailed, &now, &zero, &msg
	saved, err := c.Store.DB.JobRuns.Finish(ctx, run)
	if err != nil {
		return err
	}
	jobs.Emit(ctx, c.Store.DB, nil, job, saved, envID, runActor(saved))
	return nil
}

func runActor(run db.JobRun) jobs.Actor {
	if run.Trigger == jobs.TriggerManual && run.StartedBy != nil {
		return jobs.Actor{Type: "user", ID: *run.StartedBy}
	}
	return jobs.Actor{Type: "system", Name: "ployd-operator"}
}

// PodJobRunner runs command jobs as Kubernetes Jobs: a CronJob for the
// schedule, one Job per run now.
type PodJobRunner struct {
	Client client.Client
	Reader client.Reader
	Store  *Store
}

// Schedule implements JobRunner.
func (p *PodJobRunner) Schedule(ctx context.Context, in JobInput) error {
	cr := in.Job
	if cr.Spec.Schedule == "" {
		cj := &batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Namespace: cr.Namespace, Name: cr.Name}}
		return client.IgnoreNotFound(p.Client.Delete(ctx, cj))
	}
	return applyOwnedBy(ctx, p.Client, cr, CronJobFor(in))
}

// RunNow implements JobRunner: one Job named after the run, unless another
// run of the job is still going (then the run is skipped_overlap).
func (p *PodJobRunner) RunNow(ctx context.Context, in JobInput, run db.JobRun) error {
	going, err := activeJobs(ctx, p.Reader, in.Job.Namespace, in.Job.Spec.ID, run.ID)
	if err != nil {
		return err
	}
	if len(going) > 0 {
		job, err := p.Store.DB.Jobs.Get(ctx, run.JobID)
		if err != nil {
			return err
		}
		now, zero, msg := time.Now(), int64(0), "the previous run was still going"
		run.Status, run.FinishedAt, run.DurationMs, run.Error = jobs.StatusSkippedOverlap, &now, &zero, &msg
		saved, err := p.Store.DB.JobRuns.Finish(ctx, run)
		if err != nil {
			return err
		}
		jobs.Emit(ctx, p.Store.DB, nil, job, saved, in.EnvironmentID, runActor(saved))
		return nil
	}
	tmpl := jobTemplate(in)
	j := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: in.Job.Namespace, Name: CRName(run.ID), Labels: tmpl.Labels,
			Annotations: tmpl.Annotations},
		Spec: tmpl.Spec,
	}
	j.Labels[LabelJobRun] = run.ID
	j.Spec.Template.Labels[LabelJobRun] = run.ID
	t := true
	j.OwnerReferences = []metav1.OwnerReference{{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Job",
		Name: in.Job.Name, UID: in.Job.UID, Controller: &t, BlockOwnerDeletion: &t}}
	if err := p.Client.Create(ctx, j); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	log.FromContext(ctx).Info("command job started", "job", in.Job.Spec.ID, "run", run.ID)
	return nil
}

// activeJobs lists the Kubernetes Jobs of job jobID that have not ended,
// leaving out the run except.
func activeJobs(ctx context.Context, r client.Reader, ns, jobID, except string) ([]batchv1.Job, error) {
	var l batchv1.JobList
	if err := r.List(ctx, &l, client.InNamespace(ns), client.MatchingLabels{LabelJob: jobID, LabelComponent: ComponentJob}); err != nil {
		return nil, err
	}
	var out []batchv1.Job
	for _, j := range l.Items {
		if j.DeletionTimestamp != nil || (except != "" && j.Labels[LabelJobRun] == except) {
			continue
		}
		if _, ended := jobOutcome(&j); ended || j.Annotations[AnnotationJobRecorded] != "" {
			continue
		}
		out = append(out, j)
	}
	return out, nil
}

// CronJobFor renders a scheduled command job's CronJob.
func CronJobFor(in JobInput) *batchv1.CronJob {
	cr := in.Job
	tz := cr.Spec.TimeZone
	if tz == "" {
		tz = "UTC"
	}
	tmpl := jobTemplate(in)
	return &batchv1.CronJob{
		TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "CronJob"},
		ObjectMeta: metav1.ObjectMeta{Namespace: cr.Namespace, Name: cr.Name,
			Labels: labels(in.TeamID, in.ProjectID, "", "")},
		Spec: batchv1.CronJobSpec{
			Schedule:                   cr.Spec.Schedule,
			TimeZone:                   &tz,
			ConcurrencyPolicy:          batchv1.ForbidConcurrent,
			Suspend:                    ptr(cr.Spec.Suspend),
			StartingDeadlineSeconds:    ptr(int64(jobStartingDeadline)),
			SuccessfulJobsHistoryLimit: ptr(int32(jobHistory)),
			FailedJobsHistoryLimit:     ptr(int32(jobHistory)),
			JobTemplate:                tmpl,
		},
	}
}

// jobTemplate is one run: the command on the release's image with the
// production runtime env; activeDeadlineSeconds is the timeout and
// backoffLimit the retries.
func jobTemplate(in JobInput) batchv1.JobTemplateSpec {
	cr := in.Job
	l := labels(in.TeamID, in.ProjectID, "", in.Release.ID) // no environment label: see the package comment
	l[LabelJob] = cr.Spec.ID
	l[LabelComponent] = ComponentJob
	podLabels := map[string]string{}
	for k, v := range l {
		podLabels[k] = v
	}
	mem := in.MemoryMiB
	if mem <= 0 {
		mem = 512
	}
	timeout := int64(cr.Spec.TimeoutSeconds)
	if timeout <= 0 {
		timeout = jobs.DefaultCommandTimeoutSeconds
	}
	port := int32(workload.DefaultPort)
	if in.Release.Port != nil && *in.Release.Port > 0 {
		port = *in.Release.Port
	}
	c := corev1.Container{
		Name:    JobContainer,
		Image:   *in.Release.ImageRef,
		Command: cr.Spec.Command.Command,
		Env: []corev1.EnvVar{{Name: "PORT", Value: strconv.Itoa(int(port))}, workload.HomeEnv,
			{Name: "PLOYD_JOB", Value: in.Name}, {Name: "PLOYD_JOB_ID", Value: cr.Spec.ID},
			{Name: "PLOYD_RELEASE_ID", Value: in.Release.ID}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"),
				corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
			Limits: corev1.ResourceList{corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
		},
		SecurityContext:          workload.RestrictedContainer(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	ann := map[string]string{}
	inPod := in.Features.SQLite && in.ExecImage != ""
	if inPod {
		// Run the command in the live app pod, not in a pod of its own.
		c.Image, c.Env, c.EnvFrom = in.ExecImage, nil, nil
		c.Command = append([]string{"/app", "sqlite-guard", "exec", "--pod", CRName(in.EnvironmentID) + "-0",
			"--container", workload.ContainerName, "--"}, cr.Spec.Command.Command...)
	}
	if in.EnvSecret != "" {
		if !inPod {
			c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: in.EnvSecret}}}}
		}
		ann[AnnotationEnvSecret] = in.EnvSecret
	}
	pod := corev1.PodSpec{
		RestartPolicy:                 corev1.RestartPolicyNever,
		Containers:                    []corev1.Container{c},
		SecurityContext:               workload.RestrictedPod(),
		AutomountServiceAccountToken:  ptr(inPod),
		EnableServiceLinks:            ptr(false),
		TerminationGracePeriodSeconds: ptr(int64(30)),
	}
	if inPod {
		pod.ServiceAccountName = CRName(in.EnvironmentID) + workload.SQLiteSuffix
	}
	return batchv1.JobTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: l, Annotations: ann},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(cr.Spec.Retries),
			ActiveDeadlineSeconds:   ptr(timeout),
			TTLSecondsAfterFinished: ptr(int32(jobTTL)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec:       pod,
			},
		},
	}
}

// applyOwnedBy server-side applies o, controlled by owner.
func applyOwnedBy(ctx context.Context, c client.Client, owner client.Object, o client.Object) error {
	gvk, err := c.GroupVersionKindFor(owner)
	if err != nil {
		return err
	}
	t := true
	o.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind,
		Name: owner.GetName(), UID: owner.GetUID(), Controller: &t, BlockOwnerDeletion: &t}})
	u, err := toUnstructured(c.Scheme(), o)
	if err != nil {
		return err
	}
	return applyUnstructured(ctx, c, u)
}

// RecordRun implements reconcile.Reconciler for command jobs' Kubernetes
// Jobs: each is a run, recorded in job_runs when first seen and finished
// (output stored, events written) once it ends.
func (c *CommandJobs) RecordRun(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var k batchv1.Job
	if err := c.Reader.Get(ctx, req.NamespacedName, &k); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if k.Labels[LabelComponent] != ComponentJob || k.Annotations[AnnotationJobRecorded] != "" {
		return ctrl.Result{}, nil
	}
	job, err := c.Store.DB.Jobs.Get(ctx, k.Labels[LabelJob])
	if errors.Is(err, db.ErrNotFound) {
		return ctrl.Result{}, nil // the job went; its Kubernetes Jobs go with its CR
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	var rel *string
	if v := k.Labels[v1alpha1.LabelRelease]; v != "" {
		rel = &v
	}
	var run db.JobRun
	if id := k.Labels[LabelJobRun]; id != "" {
		if err := c.Store.DB.JobRuns.SetKubeJob(ctx, id, string(k.UID), rel); err != nil {
			return ctrl.Result{}, err
		}
		if run, err = c.Store.DB.JobRuns.Get(ctx, id); errors.Is(err, db.ErrNotFound) {
			return ctrl.Result{}, nil
		} else if err != nil {
			return ctrl.Result{}, err
		}
	} else {
		var created bool
		run, created, err = c.Store.DB.JobRuns.ClaimKubeJob(ctx, string(k.UID), db.JobRun{JobID: job.ID, ReleaseID: rel,
			Trigger: jobs.TriggerSchedule, StartedAt: k.CreationTimestamp.Time})
		if err != nil {
			return ctrl.Result{}, err
		}
		if created && k.DeletionTimestamp == nil {
			// The CronJob forbids overlap with its own runs; a run started
			// by hand is another Job, so check it here too: a new Job
			// while another of the job is going is skipped (runs are
			// recorded one at a time, so of two new ones exactly one runs).
			going, err := activeJobs(ctx, c.Reader, k.Namespace, job.ID, "")
			if err != nil {
				return ctrl.Result{}, err
			}
			for _, o := range going {
				if o.UID != k.UID {
					return ctrl.Result{}, c.skip(ctx, &k, job, run)
				}
			}
		}
	}
	if run.Status != jobs.StatusRunning {
		return ctrl.Result{}, c.markRecorded(ctx, &k, run.Status)
	}
	status, ended := jobOutcome(&k)
	if !ended {
		timeout := time.Duration(jobs.DefaultCommandTimeoutSeconds) * time.Second
		if k.Spec.ActiveDeadlineSeconds != nil {
			timeout = time.Duration(*k.Spec.ActiveDeadlineSeconds) * time.Second
		}
		start := k.CreationTimestamp.Time
		if k.Status.StartTime != nil {
			start = k.Status.StartTime.Time
		}
		left := start.Add(timeout + preDeadlineSlack).Sub(c.now())
		if left > 0 {
			return ctrl.Result{RequeueAfter: min(left, 5*time.Minute)}, nil
		}
		status = PreTimedOut // the Job controller never said so: stop waiting
	}
	return ctrl.Result{}, c.record(ctx, &k, job, run, status)
}

// skip records a scheduled run that overlapped one still going and stops
// its Job.
func (c *CommandJobs) skip(ctx context.Context, k *batchv1.Job, job db.Job, run db.JobRun) error {
	now, zero, msg := c.now(), int64(0), "the previous run was still going"
	run.Status, run.FinishedAt, run.DurationMs, run.Error = jobs.StatusSkippedOverlap, &now, &zero, &msg
	saved, err := c.Store.DB.JobRuns.Finish(ctx, run)
	if err != nil {
		return err
	}
	jobs.Emit(ctx, c.Store.DB, nil, job, saved, c.envOf(ctx, job.ProjectID), runActor(saved))
	if err := c.markRecorded(ctx, k, saved.Status); err != nil {
		return err
	}
	bg := metav1.DeletePropagationBackground
	return client.IgnoreNotFound(c.Client.Delete(ctx, k, &client.DeleteOptions{PropagationPolicy: &bg}))
}

func (c *CommandJobs) envOf(ctx context.Context, projectID string) string {
	var id string
	_ = c.Store.DB.Pool.QueryRow(ctx, `SELECT id FROM environments WHERE project_id = $1 AND kind = 'production'`,
		projectID).Scan(&id)
	return id
}

func (c *CommandJobs) markRecorded(ctx context.Context, k *batchv1.Job, status string) error {
	if k.DeletionTimestamp != nil {
		return nil
	}
	patch := client.MergeFrom(k.DeepCopy())
	if k.Annotations == nil {
		k.Annotations = map[string]string{}
	}
	k.Annotations[AnnotationJobRecorded] = status
	return client.IgnoreNotFound(c.Client.Patch(ctx, k, patch))
}

// record stores a finished run's output, finishes its row, writes its
// events and marks the Job.
func (c *CommandJobs) record(ctx context.Context, k *batchv1.Job, job db.Job, run db.JobRun, status string) error {
	logger := log.FromContext(ctx)
	var out []byte
	var exit *int32
	if c.Config.PodLogs != nil {
		limit := c.Config.MaxLogBytes
		if limit <= 0 {
			limit = defaultMaxPreLog
		}
		var err error
		if out, exit, err = c.Config.PodLogs.JobOutput(ctx, k.Namespace, k.Name, limit); err != nil {
			logger.Info("command job output could not be read", "job", k.Name, "err", err.Error())
			out = []byte(fmt.Sprintf("[ployd] the output could not be read: %v\n", err))
		}
	}
	if status == PreSucceeded && exit != nil && *exit != 0 {
		status = PreFailed
	}
	out = c.redact(ctx, k, out)
	timeout := time.Duration(0)
	if k.Spec.ActiveDeadlineSeconds != nil {
		timeout = time.Duration(*k.Spec.ActiveDeadlineSeconds) * time.Second
	}
	header := fmt.Sprintf("[ployd] job %s, run %s: %s\n", job.Name, run.ID, strings.Join(commandOf(k), " "))
	footer := "[ployd] " + describeRun(status, exit, timeout) + "\n"
	whole := append(append([]byte(header), out...), footer...)
	var logKey *string
	if c.Config.Logs != nil {
		key := JobLogKey(run.ID)
		if err := c.Config.Logs.Put(ctx, key, whole, "text/plain; charset=utf-8"); err != nil {
			logger.Info("command job output could not be stored", "key", key, "err", err.Error())
		} else {
			logKey = &key
		}
	}
	tail := whole
	if len(tail) > preLogTail {
		tail = tail[len(tail)-preLogTail:]
		if i := bytes.IndexByte(tail, '\n'); i >= 0 && i < len(tail)-1 {
			tail = tail[i+1:]
		}
	}
	end := c.now()
	if k.Status.CompletionTime != nil {
		end = k.Status.CompletionTime.Time
	} else if t := lastTransition(k); !t.IsZero() {
		end = t
	}
	dur := max(end.Sub(run.StartedAt).Milliseconds(), 0)
	attempts := int(k.Status.Succeeded + k.Status.Failed)
	if attempts == 0 {
		attempts = 1
	}
	tailS := strings.ToValidUTF8(string(tail), "?")
	run.Status, run.FinishedAt, run.DurationMs, run.Attempts = status, &end, &dur, attempts
	run.LogKey, run.LogTail = logKey, &tailS
	if exit != nil {
		e := int(*exit)
		run.ExitCode = &e
	}
	if status != PreSucceeded {
		msg := describeRun(status, exit, timeout)
		if l := lastLine(out); l != "" {
			msg += ": " + l
		}
		run.Error = &msg
	}
	saved, err := c.Store.DB.JobRuns.Finish(ctx, run)
	if err != nil {
		return err
	}
	jobs.Emit(ctx, c.Store.DB, nil, job, saved, c.envOf(ctx, job.ProjectID), runActor(saved))
	if err := c.markRecorded(ctx, k, status); err != nil {
		return err
	}
	if status == PreTimedOut && k.Status.CompletionTime == nil {
		bg := metav1.DeletePropagationBackground
		_ = c.Client.Delete(ctx, k, &client.DeleteOptions{PropagationPolicy: &bg})
	}
	logger.Info("command job finished", "job", job.ID, "run", run.ID, "status", status)
	return nil
}

func commandOf(k *batchv1.Job) []string {
	for _, ct := range k.Spec.Template.Spec.Containers {
		if ct.Name == JobContainer {
			if n := len(ct.Command); n > 0 {
				return ct.Command[n-1:] // the command itself, not /bin/sh -c
			}
		}
	}
	return nil
}

func lastTransition(k *batchv1.Job) time.Time {
	var t time.Time
	for _, c := range k.Status.Conditions {
		if c.Status == corev1.ConditionTrue && c.LastTransitionTime.After(t) {
			t = c.LastTransitionTime.Time
		}
	}
	return t
}

func describeRun(status string, exit *int32, timeout time.Duration) string {
	switch status {
	case PreSucceeded:
		return "the command succeeded"
	case PreTimedOut:
		if timeout <= 0 {
			return "the command did not finish in time"
		}
		return "the command did not finish within " + timeout.String()
	}
	if exit != nil {
		return "the command exited " + strconv.Itoa(int(*exit))
	}
	return "the command failed"
}

// redact masks the runtime env values in the output.
func (c *CommandJobs) redact(ctx context.Context, k *batchv1.Job, out []byte) []byte {
	name := k.Annotations[AnnotationEnvSecret]
	if name == "" || len(out) == 0 {
		return out
	}
	var sec corev1.Secret
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: k.Namespace, Name: name}, &sec); err != nil {
		return out
	}
	vals := make([]string, 0, len(sec.Data))
	for _, v := range sec.Data {
		vals = append(vals, string(v))
	}
	return logs.NewRedactor(vals...).Redact(out)
}

// setupCommandJobs registers the command job controllers.
func setupCommandJobs(mgr ctrl.Manager, c *CommandJobs) error {
	cl := mgr.GetClient()
	jobsOfEnv := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		env, ok := o.(*v1alpha1.Environment)
		if !ok || env.Spec.Kind != v1alpha1.EnvironmentProduction || env.Labels[v1alpha1.LabelProject] == "" {
			return nil
		}
		var l v1alpha1.JobList
		if err := cl.List(ctx, &l, client.InNamespace(env.Namespace),
			client.MatchingLabels{v1alpha1.LabelProject: env.Labels[v1alpha1.LabelProject]}); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(l.Items))
		for _, j := range l.Items {
			if j.Spec.Type == v1alpha1.JobCommand {
				out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: j.Namespace, Name: j.Name}})
			}
		}
		return out
	})
	if err := ctrl.NewControllerManagedBy(mgr).Named("commandjob").For(&v1alpha1.Job{}).
		Owns(&batchv1.CronJob{}).Watches(&v1alpha1.Environment{}, jobsOfEnv).
		Complete(reconcile.Func(c.Reconcile)); err != nil {
		return err
	}
	ours := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetLabels()[LabelComponent] == ComponentJob
	})
	return ctrl.NewControllerManagedBy(mgr).Named("jobrun").
		For(&batchv1.Job{}, builder.WithPredicates(ours)).
		Complete(reconcile.Func(c.RecordRun))
}
