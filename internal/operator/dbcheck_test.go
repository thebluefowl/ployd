// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/internal/extdb"
	"github.com/thebluefowl/ployd/migrations"
)

func dbStore(t *testing.T) *db.Store {
	t.Helper()
	ctx := context.Background()
	url := dbtest.NewDatabase(t)
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	keys, err := envelope.NewStaticKeys("k1", map[string][]byte{"k1": make([]byte, envelope.KeySize)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.Open(ctx, url, envelope.NewLocal(keys))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func onlyJob(t *testing.T, c client.Client, ns string) batchv1.Job {
	t.Helper()
	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("%d jobs", len(jobs.Items))
	}
	return jobs.Items[0]
}

// finishJob plays the Job controller and the kubelet: the Job completes
// and its pod's termination message holds res.
func finishJob(t *testing.T, c client.Client, job batchv1.Job, res string) {
	t.Helper()
	ctx := context.Background()
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, &job); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: job.Namespace, Name: job.Name + "-abc",
		Labels: map[string]string{"batch.kubernetes.io/job-name": job.Name}},
		Spec: job.Spec.Template.Spec}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: DBCheckContainer,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: res}}}}
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

// WP-23: a reachability test runs from a short-lived, restricted pod in the
// team namespace, is given no credentials, and its result is recorded.
func TestDBCheckerRunsATestPod(t *testing.T) {
	ctx := context.Background()
	s := dbStore(t)
	team, err := s.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.DBConnections.Create(ctx, db.DBConnection{TeamID: team.ID, Name: "main", Engine: "postgres",
		URL: "postgres://app:Hunter2Pw@db.example.com/app?password=Hunter2Q", TLSMode: "verify-full"}, true)
	if err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(Scheme()).WithStatusSubresource(&batchv1.Job{}, &corev1.Pod{}).Build()
	ensured := ""
	now := time.Now()
	c := &DBChecker{Client: k8s, Reader: k8s, Store: &Store{DB: s}, Image: "registry.example/ployd-operator:v1",
		DenyCIDRs: []string{"203.0.113.0/24"}, EnsureNamespace: func(_ context.Context, id string) error { ensured = id; return nil },
		Now: func() time.Time { return now }}

	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if ensured != team.ID {
		t.Fatalf("namespace of %q ensured", ensured)
	}
	job := onlyJob(t, k8s, team.Namespace)
	if job.Labels[LabelComponent] != ComponentDBCheck || job.Labels[LabelDBConnection] != conn.ID ||
		*job.Spec.BackoffLimit != 0 || *job.Spec.ActiveDeadlineSeconds != 60 || job.Spec.TTLSecondsAfterFinished == nil {
		t.Fatalf("job %+v", job.ObjectMeta)
	}
	pod := job.Spec.Template.Spec
	ctr := pod.Containers[0]
	if *pod.AutomountServiceAccountToken || !*pod.SecurityContext.RunAsNonRoot || *pod.SecurityContext.RunAsUser != 1000 ||
		pod.SecurityContext.SeccompProfile == nil || *ctr.SecurityContext.AllowPrivilegeEscalation ||
		ctr.SecurityContext.Capabilities.Drop[0] != "ALL" || !*ctr.SecurityContext.ReadOnlyRootFilesystem ||
		ctr.Resources.Limits.Memory().IsZero() || ctr.Args[0] != "dbcheck" || ctr.Image != c.Image {
		t.Fatalf("pod is not restricted: %+v", pod)
	}
	if _, ok := job.Spec.Template.Labels["ployd.dev/environment"]; ok {
		t.Fatal("the test pod must not be selected by an app Service")
	}
	b, _ := json.Marshal(ctr.Env)
	if strings.Contains(string(b), "Hunter2") || strings.Contains(string(b), "app:") {
		t.Fatalf("credentials reached the test pod: %s", b)
	}
	var spec extdb.Spec
	for _, e := range ctr.Env {
		if e.Name == extdb.EnvSpec {
			_ = json.Unmarshal([]byte(e.Value), &spec)
		}
		if e.Name == extdb.EnvDenyCIDRs && e.Value != "203.0.113.0/24" {
			t.Fatalf("deny %q", e.Value)
		}
	}
	if spec.Targets[0] != "db.example.com:5432" || spec.TLS != "verify-full" {
		t.Fatalf("spec %+v", spec)
	}

	// Still running: nothing recorded, the Job stays.
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.DBConnections.Get(ctx, conn.ID); got.CheckRequestedAt == nil {
		t.Fatal("recorded while running")
	}

	finishJob(t, k8s, job, `{"ok":true,"message":"db.example.com:5432 reachable, TLS certificate verified"}`)
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := s.DBConnections.Get(ctx, conn.ID)
	if got.CheckRequestedAt != nil || got.LastCheckOK == nil || !*got.LastCheckOK || !strings.Contains(*got.LastCheckNote, "verified") {
		t.Fatalf("recorded %+v", got)
	}
	var jobs batchv1.JobList
	_ = k8s.List(ctx, &jobs, client.InNamespace(team.Namespace))
	if len(jobs.Items) != 0 {
		t.Fatal("finished Job not deleted")
	}

	// A new request while an older test runs: the old Job goes, the new
	// one is tested, and the old result is never recorded over it.
	first, _ := s.DBConnections.RequestCheck(ctx, conn.ID)
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	old := onlyJob(t, k8s, team.Namespace)
	time.Sleep(time.Millisecond)
	second, _ := s.DBConnections.RequestCheck(ctx, conn.ID)
	if !second.CheckRequestedAt.After(*first.CheckRequestedAt) {
		t.Fatal("clock")
	}
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	cur := onlyJob(t, k8s, team.Namespace)
	if cur.Name == old.Name || cur.Name != DBCheckJobName(conn.ID, *second.CheckRequestedAt) {
		t.Fatalf("job %s after %s", cur.Name, old.Name)
	}

	// A test that never ends is recorded as failed after its deadline.
	now = now.Add(time.Hour)
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ = s.DBConnections.Get(ctx, conn.ID)
	if got.CheckRequestedAt != nil || *got.LastCheckOK || !strings.Contains(*got.LastCheckNote, "did not finish") {
		t.Fatalf("timeout %+v", got)
	}
}

// Without a test image every test is recorded as not configured, and a
// URL that no longer validates is reported, not run.
func TestDBCheckerWithoutImage(t *testing.T) {
	ctx := context.Background()
	s := dbStore(t)
	team, _ := s.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"})
	conn, err := s.DBConnections.Create(ctx, db.DBConnection{TeamID: team.ID, Name: "main", Engine: "postgres",
		URL: "postgres://db.example.com/app"}, true)
	if err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(Scheme()).Build()
	c := &DBChecker{Client: k8s, Reader: k8s, Store: &Store{DB: s}}
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := s.DBConnections.Get(ctx, conn.ID)
	if got.CheckRequestedAt != nil || *got.LastCheckOK || !strings.Contains(*got.LastCheckNote, "not configured") {
		t.Fatalf("%+v", got)
	}
}
