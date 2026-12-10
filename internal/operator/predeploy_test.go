// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

func preRelease(source v1alpha1.ReleaseSource, cfg string) *v1alpha1.Release {
	r := &v1alpha1.Release{Spec: v1alpha1.ReleaseSpec{ID: "rel_x", Source: source,
		Workload: v1alpha1.Workload{Type: v1alpha1.WorkloadNodeServer,
			NodeServer: &v1alpha1.NodeServerWorkload{Image: "img@sha256:00", Port: 8080}}}}
	r.Name = "rel-x"
	if cfg != "" {
		r.Spec.ResolvedConfig = &runtime.RawExtension{Raw: []byte(cfg)}
	}
	return r
}

func TestPreDeployOf(t *testing.T) {
	for _, c := range []struct {
		cfg  string
		cmd  string
		want time.Duration
	}{
		{``, "", DefaultPreDeployTimeout},
		{`{"server":{}}`, "", DefaultPreDeployTimeout},
		{`{"deploy":{"pre":" npm run migrate "}}`, "npm run migrate", DefaultPreDeployTimeout},
		{`{"deploy":{"pre":"x","pre_timeout":"90s"}}`, "x", 90 * time.Second},
		{`{"deploy":{"pre":"x","pre_timeout":"bogus"}}`, "x", DefaultPreDeployTimeout},
		{`not json`, "", DefaultPreDeployTimeout},
	} {
		cmd, d := PreDeployOf(preRelease(v1alpha1.SourceDeploy, c.cfg), 0)
		if cmd != c.cmd || d != c.want {
			t.Errorf("%s: %q %s", c.cfg, cmd, d)
		}
	}
	if _, d := PreDeployOf(preRelease(v1alpha1.SourceDeploy, ""), time.Minute); d != time.Minute {
		t.Errorf("configured default: %s", d)
	}
}

// A rollback re-points to an image whose migrations already ran: no
// command, and nothing touches the cluster (the PreDeployer has no client).
func TestPreDeploySkipsRollbacksAndReleasesWithoutPre(t *testing.T) {
	p := &PreDeployer{}
	env := &v1alpha1.Environment{}
	for _, rel := range []*v1alpha1.Release{
		preRelease(v1alpha1.SourceRollback, `{"deploy":{"pre":"npm run migrate"}}`),
		preRelease(v1alpha1.SourceDeploy, `{"build":{"framework":"node"}}`),
	} {
		done, err := p.Run(context.Background(), workload.Input{Environment: env, Release: rel})
		if !done || err != nil {
			t.Errorf("%s: %v %v", rel.Spec.Source, done, err)
		}
	}
}

func TestPreDeployJobShape(t *testing.T) {
	env := &v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{ID: "env_e"}}
	env.Namespace, env.Name = "ployd-t-acme", "env-e"
	in := workload.Input{Environment: env, Release: preRelease(v1alpha1.SourceDeploy, ""), TeamID: "team_t",
		ProjectID: "prj_p", EnvSecret: "env-e-env", MemoryMiB: 256}
	j := preDeployJob(in, "pre-rel-x", "npm run migrate", 90*time.Second)
	c := j.Spec.Template.Spec.Containers[0]
	if *j.Spec.ActiveDeadlineSeconds != 90 || *j.Spec.BackoffLimit != 0 || c.Resources.Limits.Memory().Value() != 256<<20 {
		t.Fatalf("job %+v", j.Spec)
	}
	env3 := map[string]string{}
	for _, e := range c.Env {
		env3[e.Name] = e.Value
	}
	if env3["PORT"] != "8080" || env3["PLOYD_RELEASE_ID"] != "rel_x" || env3["PLOYD_PRE_DEPLOY"] != "1" {
		t.Fatalf("env %v", c.Env)
	}
	pod := j.Spec.Template.Labels
	if _, ok := pod[v1alpha1.LabelEnvironment]; ok || pod[v1alpha1.LabelRelease] != "rel_x" ||
		pod[LabelComponent] != ComponentPreDeploy || pod[v1alpha1.LabelTeam] != "team_t" {
		t.Fatalf("pod labels %v", pod)
	}
	if j.Labels[v1alpha1.LabelEnvironment] != "env_e" {
		t.Fatalf("job labels %v", j.Labels)
	}
	if *j.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatal("service account token mounted")
	}
}

func TestPreDeployOutcomeMessages(t *testing.T) {
	three := int32(3)
	if got := describe(PreFailed, &three, time.Minute); got != "the pre-deploy command exited 3" {
		t.Error(got)
	}
	if got := describe(PreTimedOut, nil, time.Minute); got != "the pre-deploy command did not finish within 1m0s" {
		t.Error(got)
	}
	if done, err := outcome(PreSucceeded, ""); !done || err != nil {
		t.Error(done, err)
	}
	if _, err := outcome(PreFailed, ""); err == nil {
		t.Error("failure accepted")
	}
	if got := lastLine([]byte("a\nb\nlast one\n\n")); got != "last one" {
		t.Error(got)
	}
}

func TestKubePodLogs(t *testing.T) {
	old := metav1.NewTime(time.Now().Add(-time.Minute))
	pod := func(name string, at metav1.Time, exit int32) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, CreationTimestamp: at,
			Labels: map[string]string{"batch.kubernetes.io/job-name": "pre-rel-x"}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: PreContainer,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit}}}}}}
	}
	cs := fake.NewClientset(pod("a", old, 1), pod("b", metav1.Now(), 7))
	out, exit, err := KubePodLogs{Client: cs}.JobOutput(context.Background(), "ns", "pre-rel-x", 1<<20)
	if err != nil || exit == nil || *exit != 7 || len(out) == 0 {
		t.Fatalf("%q %v %v", out, exit, err)
	}
	out, exit, err = KubePodLogs{Client: cs}.JobOutput(context.Background(), "ns", "pre-other", 1<<20)
	if err != nil || exit != nil || out != nil {
		t.Fatalf("no pod: %q %v %v", out, exit, err)
	}
}
