// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

func commandInput(schedule, tz string, suspend bool) JobInput {
	img, port := "registry.example/acme/web@sha256:00", int32(8080)
	cr := &v1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "ployd-t-acme", Name: "job-x"},
		Spec: v1alpha1.JobSpec{ID: "job_x", Type: v1alpha1.JobCommand, Schedule: schedule, TimeZone: tz,
			Command: &v1alpha1.CommandJob{Command: []string{"sh", "-c", "npm run backfill"}}, TimeoutSeconds: 3600,
			Retries: 1, Suspend: suspend}}
	return JobInput{Job: cr, Name: "backfill", TeamID: "team_t", ProjectID: "prj_p", EnvironmentID: "env_e",
		Release:   ReleaseRow{ID: "rel_r", Workload: "node-server", ImageRef: &img, Port: &port},
		EnvSecret: "env-e-env", MemoryMiB: 256}
}

// A scheduled command job is a CronJob on the production image: its time
// zone, Forbid, the job's timeout as activeDeadlineSeconds and its retries
// as backoffLimit, the production runtime env, restricted security, and no
// environment label on its pods (the app Service selects on it).
func TestCronJobFor(t *testing.T) {
	cj := CronJobFor(commandInput("*/5 * * * *", "Asia/Tokyo", true))
	sp := cj.Spec
	if cj.Name != "job-x" || cj.Namespace != "ployd-t-acme" || sp.Schedule != "*/5 * * * *" || *sp.TimeZone != "Asia/Tokyo" ||
		sp.ConcurrencyPolicy != batchv1.ForbidConcurrent || !*sp.Suspend || *sp.StartingDeadlineSeconds != jobStartingDeadline {
		t.Fatalf("cronjob: %+v %+v", cj.ObjectMeta, sp)
	}
	js := sp.JobTemplate.Spec
	if *js.ActiveDeadlineSeconds != 3600 || *js.BackoffLimit != 1 || js.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("job spec: %+v", js)
	}
	l := sp.JobTemplate.Labels
	if l[LabelJob] != "job_x" || l[LabelComponent] != ComponentJob || l[v1alpha1.LabelRelease] != "rel_r" ||
		l[v1alpha1.LabelTeam] != "team_t" || sp.JobTemplate.Annotations[AnnotationEnvSecret] != "env-e-env" {
		t.Fatalf("labels: %v %v", l, sp.JobTemplate.Annotations)
	}
	pod := js.Template
	if _, ok := pod.Labels[v1alpha1.LabelEnvironment]; ok || pod.Labels[LabelJob] != "job_x" {
		t.Fatalf("pod labels: %v", pod.Labels)
	}
	c := pod.Spec.Containers[0]
	if c.Name != JobContainer || c.Image != "registry.example/acme/web@sha256:00" || len(c.Command) != 3 ||
		c.Command[2] != "npm run backfill" || len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != "env-e-env" ||
		c.Resources.Limits.Memory().Value() != 256<<20 {
		t.Fatalf("container: %+v", c)
	}
	sc, psc := c.SecurityContext, pod.Spec.SecurityContext
	if !*sc.RunAsNonRoot || *sc.AllowPrivilegeEscalation || len(sc.Capabilities.Drop) != 1 ||
		sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || !*psc.RunAsNonRoot ||
		*pod.Spec.AutomountServiceAccountToken {
		t.Fatalf("security: %+v %+v", sc, psc)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["HOME"] != "/tmp" || env["PLOYD_JOB"] != "backfill" || env["PORT"] != "8080" || env["PLOYD_RELEASE_ID"] != "rel_r" {
		t.Fatalf("env: %v", env)
	}
	if tz := *CronJobFor(commandInput("@daily", "", false)).Spec.TimeZone; tz != "UTC" {
		t.Fatalf("default time zone %q", tz)
	}
}

// KubePodLogs reads the container it is told to (command jobs: "job").
func TestKubePodLogsContainer(t *testing.T) {
	cs := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p",
		Labels: map[string]string{"batch.kubernetes.io/job-name": "run-x"}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: JobContainer,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 3}}}}}})
	_, exit, err := KubePodLogs{Client: cs, Container: JobContainer}.JobOutput(context.Background(), "ns", "run-x", 1<<20)
	if err != nil || exit == nil || *exit != 3 {
		t.Fatalf("%v %v", exit, err)
	}
	if _, exit, _ := (KubePodLogs{Client: cs}).JobOutput(context.Background(), "ns", "run-x", 1<<20); exit != nil {
		t.Fatalf("pre container read: %v", *exit)
	}
}

// activeJobs leaves out ended, recorded and deleting Jobs and the run
// itself.
func TestActiveJobsFilter(t *testing.T) {
	mk := func(name, run string, ended bool, ann string) *batchv1.Job {
		j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name,
			Labels: map[string]string{LabelJob: "job_x", LabelComponent: ComponentJob}}}
		if run != "" {
			j.Labels[LabelJobRun] = run
		}
		if ann != "" {
			j.Annotations = map[string]string{AnnotationJobRecorded: ann}
		}
		if ended {
			j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		}
		return j
	}
	c := ctrlfake.NewClientBuilder().WithScheme(Scheme()).WithObjects(mk("a", "", false, ""), mk("b", "", true, ""),
		mk("c", "", false, "failed"), mk("d", "run_d", false, "")).Build()
	got, err := activeJobs(context.Background(), c, "ns", "job_x", "run_d")
	if err != nil || len(got) != 1 || got[0].Name != "a" {
		t.Fatalf("%v %v", got, err)
	}
}

// A SQLite app's command runs in the live app pod (the one writer), through
// a Job like any other: its container only execs there, with the
// environment's ServiceAccount and no env of its own.
func TestCommandJobExecsIntoSQLitePod(t *testing.T) {
	in := commandInput("", "", false)
	in.Features.SQLite, in.ExecImage = true, "ployd/ployd-operator:test"
	pod := jobTemplate(in).Spec.Template.Spec
	c := pod.Containers[0]
	want := []string{"/app", "sqlite-guard", "exec", "--pod", "env-e-0", "--container", "app", "--", "sh", "-c", "npm run backfill"}
	if c.Image != in.ExecImage || len(c.Command) != len(want) || len(c.EnvFrom) != 0 || len(c.Env) != 0 {
		t.Fatalf("container: %+v", c)
	}
	for i := range want {
		if c.Command[i] != want[i] {
			t.Fatalf("command %v", c.Command)
		}
	}
	if pod.ServiceAccountName != "env-e-sqlite" || !*pod.AutomountServiceAccountToken {
		t.Fatalf("service account: %q", pod.ServiceAccountName)
	}
	if jobTemplate(in).Annotations[AnnotationEnvSecret] != "env-e-env" {
		t.Fatal("the run's output is still masked with the runtime env")
	}
}
