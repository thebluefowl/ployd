// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

// WP-30: the pre-deploy command against a real API server. envtest runs no
// Job controller or kubelet, so the tests play their part: they write the
// Job's status and hand the operator the pod's output (fakePodLogs).
package operator_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
)

// fakePodLogs is the kubelet's log endpoint: output and exit code per Job.
type fakePodLogs struct {
	mu  sync.Mutex
	out map[string]podOutput
}

type podOutput struct {
	out  string
	exit int32
}

func (f *fakePodLogs) set(ns, job, out string, exit int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out[ns+"/"+job] = podOutput{out, exit}
}

func (f *fakePodLogs) JobOutput(_ context.Context, ns, job string, limit int64) ([]byte, *int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.out[ns+"/"+job]
	if !ok {
		return nil, nil, nil
	}
	b := []byte(o.out)
	if int64(len(b)) > limit {
		b = b[:limit]
	}
	return b, &o.exit, nil
}

// fakeLogStore is object storage.
type fakeLogStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (f *fakeLogStore) Put(_ context.Context, key string, body []byte, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objs[key] = append([]byte(nil), body...)
	return nil
}

func (f *fakeLogStore) get(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objs[key]
	return b, ok
}

var (
	preLogs  = &fakePodLogs{out: map[string]podOutput{}}
	preStore = &fakeLogStore{objs: map[string][]byte{}}
)

func preJob(t *testing.T, s seeded, rel db.Release) *batchv1.Job {
	t.Helper()
	var j batchv1.Job
	eventually(t, "pre-deploy Job", func() error {
		return k8sClient.Get(context.Background(), types.NamespacedName{Namespace: s.ns(),
			Name: operator.PreDeployJobName(operator.CRName(rel.ID))}, &j)
	})
	return &j
}

// finishJob plays the Job controller.
func finishJob(t *testing.T, j *batchv1.Job, ok bool, reason string) {
	t.Helper()
	now := metav1.Now()
	start := metav1.NewTime(now.Add(-3 * time.Second))
	j.Status.StartTime = &start
	if ok {
		j.Status.Succeeded = 1
		j.Status.CompletionTime = &now
		j.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
	} else {
		j.Status.Failed = 1
		j.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: reason, LastTransitionTime: now},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: reason, LastTransitionTime: now},
		}
	}
	if err := k8sClient.Status().Update(context.Background(), j); err != nil {
		t.Fatal(err)
	}
}

func preEvent(t *testing.T, envID string) db.Event {
	t.Helper()
	var evs []db.Event
	eventually(t, "deploy.pre.finished", func() error {
		if evs = deployEventsOf(t, envID, "deploy.pre.finished"); len(evs) == 0 {
			return fmt.Errorf("no event yet")
		}
		return nil
	})
	if len(evs) != 1 {
		t.Fatalf("%d deploy.pre.finished events", len(evs))
	}
	validateEvent(t, evs[0])
	return evs[0]
}

// The pre-deploy command runs once as a Job on the new release's image with
// the environment's runtime env, before anything of the release is
// rendered; when it succeeds the rollout starts, its output is stored (env
// values masked) and deploy.pre.finished is written once.
func TestPreDeployRunsBeforeRollout(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "pre-ok")
	if _, err := store.EnvVars.Create(ctx, db.EnvVar{ProjectID: s.prj.ID, Key: "DATABASE_URL", Kind: "runtime",
		Scope: "production", Value: "postgres://user:hunter2-secret@db/app"}); err != nil {
		t.Fatal(err)
	}
	rel := seedServerRelease(t, s, s.env.ID, image(21), map[string]any{
		"deploy": map[string]any{"pre": "npm run migrate", "pre_timeout": "2m"}})
	name := operator.CRName(s.env.ID)
	j := preJob(t, s, rel)
	admitted(t, s.ns(), "the pre-deploy Job's pod", j.Spec.Template.Spec) // WP-18: restricted

	c := j.Spec.Template.Spec.Containers[0]
	switch {
	case c.Image != image(21):
		t.Fatal("image", c.Image)
	case strings.Join(c.Command, " ") != "/bin/sh -c npm run migrate":
		t.Fatal("command", c.Command)
	case len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != name+operator.EnvSecretSuffix:
		t.Fatal("envFrom", c.EnvFrom)
	case *j.Spec.BackoffLimit != 0 || *j.Spec.ActiveDeadlineSeconds != 120:
		t.Fatal("backoff/deadline", *j.Spec.BackoffLimit, *j.Spec.ActiveDeadlineSeconds)
	case j.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever:
		t.Fatal("restart policy")
	case len(j.OwnerReferences) != 1 || j.OwnerReferences[0].Kind != "Environment":
		t.Fatal("owner", j.OwnerReferences)
	case j.Labels[v1alpha1.LabelEnvironment] != s.env.ID || j.Labels[v1alpha1.LabelRelease] != rel.ID:
		t.Fatal("job labels", j.Labels)
	}
	// The app Service selects pods by environment: the pre pod must not
	// match it.
	if _, ok := j.Spec.Template.Labels[v1alpha1.LabelEnvironment]; ok {
		t.Fatal("pre pod carries the environment label", j.Spec.Template.Labels)
	}
	var sec corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name + operator.EnvSecretSuffix}, &sec); err != nil {
		t.Fatalf("the env Secret exists before the Job runs: %v", err)
	}
	// While it runs, nothing of the release is rendered.
	time.Sleep(time.Second)
	if _, err := getDeployment(s.ns(), name); !apierrors.IsNotFound(err) {
		t.Fatalf("Deployment rendered before the pre-deploy command finished: %v", err)
	}
	env, err := getEnv(s)
	if err != nil {
		t.Fatal(err)
	}
	if cnd := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionReady); cnd == nil || cnd.Reason != "PreDeploy" {
		t.Fatalf("condition while running: %+v", env.Status.Conditions)
	}

	preLogs.set(s.ns(), j.Name, "> migrate\nconnecting to postgres://user:hunter2-secret@db/app\n2 migrations applied\n", 0)
	finishJob(t, j, true, "")
	eventually(t, "rollout after the pre-deploy command", func() error {
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		if d.Spec.Template.Labels[v1alpha1.LabelRelease] != rel.ID {
			return fmt.Errorf("template %v", d.Spec.Template.Labels)
		}
		rolledOut(t, d)
		return nil
	})
	eventually(t, "deployed", func() error {
		if _, deployed, _ := envState(t, s.env.ID); deployed == nil || *deployed != rel.ID {
			return fmt.Errorf("deployed %v", deployed)
		}
		return nil
	})
	ev := preEvent(t, s.env.ID)
	d := ev.Data
	if d["status"] != "succeeded" || d["releaseId"] != rel.ID || d["command"] != "npm run migrate" ||
		d["logKey"] != operator.PreDeployLogKey(rel.ID) || fmt.Sprint(d["exitCode"]) != "0" {
		t.Fatalf("event data %v", d)
	}
	log := fmt.Sprint(d["log"])
	whole, ok := preStore.get(operator.PreDeployLogKey(rel.ID))
	if !ok || !strings.Contains(string(whole), "2 migrations applied") || !strings.Contains(log, "2 migrations applied") {
		t.Fatalf("stored output %q, event log %q", whole, log)
	}
	if strings.Contains(string(whole), "hunter2") || strings.Contains(log, "hunter2") {
		t.Fatal("runtime env value in the output")
	}
	// Reconciling again neither reruns the command nor writes a second event.
	if _, err := store.Outbox.Enqueue(ctx, "environment", s.env.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if evs := deployEventsOf(t, s.env.ID, "deploy.pre.finished"); len(evs) != 1 {
		t.Fatalf("%d events", len(evs))
	}
}

// A failing pre-deploy command fails the deploy (deploy.failed,
// pre_deploy_failed, with its output) and the previous release keeps
// serving untouched. The command is never run a second time, even when its
// Job is deleted.
func TestPreDeployFailureKeepsOldRelease(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "pre-fail")
	name := operator.CRName(s.env.ID)
	rel1 := seedServerRelease(t, s, s.env.ID, image(22), nil)
	eventually(t, "first rollout", func() error {
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		if d.Spec.Template.Labels[v1alpha1.LabelRelease] != rel1.ID {
			return fmt.Errorf("template %v", d.Spec.Template.Labels)
		}
		rolledOut(t, d)
		env, err := getEnv(s)
		if err != nil {
			return err
		}
		if env.Status.CurrentRelease != operator.CRName(rel1.ID) {
			return fmt.Errorf("status %+v", env.Status)
		}
		return nil
	})

	rel2 := seedServerRelease(t, s, s.env.ID, image(23), map[string]any{"deploy": map[string]any{"pre": "./migrate.sh"}})
	j := preJob(t, s, rel2)
	if *j.Spec.ActiveDeadlineSeconds != int64(operator.DefaultPreDeployTimeout/time.Second) {
		t.Fatal("default deadline", *j.Spec.ActiveDeadlineSeconds)
	}
	preLogs.set(s.ns(), j.Name, "applying 0042_users\nERROR: relation \"users\" already exists\n", 3)
	finishJob(t, j, false, batchv1.JobReasonBackoffLimitExceeded)
	eventually(t, "deploy failed", func() error {
		env, err := getEnv(s)
		if err != nil {
			return err
		}
		c := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionReady)
		if env.Status.Phase != v1alpha1.PhaseFailed || c == nil || c.Reason != "PreDeployFailed" {
			return fmt.Errorf("status %+v", env.Status)
		}
		if env.Status.CurrentRelease != operator.CRName(rel1.ID) {
			t.Fatalf("current release moved to %s", env.Status.CurrentRelease)
		}
		return nil
	})
	state, deployed, failed := envState(t, s.env.ID)
	if state != "failed" || *deployed != rel1.ID || failed == nil || *failed != rel2.ID {
		t.Fatalf("state %s deployed %v failed %v", state, deployed, failed)
	}
	// The old release's Deployment was never touched.
	if d, _ := getDeployment(s.ns(), name); d.Spec.Template.Labels[v1alpha1.LabelRelease] != rel1.ID {
		t.Fatal("Deployment moved to the failed release")
	}
	evs := deployEventsOf(t, s.env.ID, "deploy.failed")
	if len(evs) != 1 || evs[0].Data["reason"] != "pre_deploy_failed" || evs[0].Data["releaseId"] != rel2.ID ||
		!strings.Contains(fmt.Sprint(evs[0].Data["message"]), "exited 3") ||
		!strings.Contains(fmt.Sprint(evs[0].Data["message"]), "already exists") {
		t.Fatalf("deploy.failed: %+v", evs)
	}
	validateEvent(t, evs[0])
	ev := preEvent(t, s.env.ID)
	if ev.Data["status"] != "failed" || fmt.Sprint(ev.Data["exitCode"]) != "3" ||
		!strings.Contains(fmt.Sprint(ev.Data["log"]), "0042_users") {
		t.Fatalf("deploy.pre.finished %v", ev.Data)
	}

	// Deleting the Job does not run the command again.
	if err := k8sClient.Delete(ctx, j, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Job gone", func() error {
		err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: j.Name}, &batchv1.Job{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("still there: %w", err)
	})
	if _, err := store.Outbox.Enqueue(ctx, "environment", s.env.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: j.Name}, &batchv1.Job{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the pre-deploy command was started again: %v", err)
	}
	if evs := deployEventsOf(t, s.env.ID, "deploy.failed"); len(evs) != 1 {
		t.Fatalf("%d deploy.failed events", len(evs))
	}
	if env, _ := getEnv(s); env.Status.CurrentRelease != operator.CRName(rel1.ID) {
		t.Fatal("current release moved")
	}
}

// A command that outlives its timeout (the Job's deadline) fails the
// deploy as timed_out.
func TestPreDeployTimeout(t *testing.T) {
	s := seedProject(t, "pre-slow")
	rel := seedServerRelease(t, s, s.env.ID, image(24), map[string]any{
		"deploy": map[string]any{"pre": "sleep 3600", "pre_timeout": "30s"}})
	j := preJob(t, s, rel)
	if *j.Spec.ActiveDeadlineSeconds != 30 {
		t.Fatal("deadline", *j.Spec.ActiveDeadlineSeconds)
	}
	finishJob(t, j, false, batchv1.JobReasonDeadlineExceeded)
	ev := preEvent(t, s.env.ID)
	if ev.Data["status"] != "timed_out" {
		t.Fatalf("deploy.pre.finished %v", ev.Data)
	}
	eventually(t, "deploy.failed", func() error {
		evs := deployEventsOf(t, s.env.ID, "deploy.failed")
		if len(evs) != 1 {
			return fmt.Errorf("%d events", len(evs))
		}
		if !strings.Contains(fmt.Sprint(evs[0].Data["message"]), "did not finish within 30s") {
			t.Fatalf("message %v", evs[0].Data)
		}
		return nil
	})
	if _, err := getDeployment(s.ns(), operator.CRName(s.env.ID)); !apierrors.IsNotFound(err) {
		t.Fatalf("Deployment rendered for a release whose pre-deploy command timed out: %v", err)
	}
}
