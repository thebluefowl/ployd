// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thebluefowl/ployd/internal/operator/workload"
)

func sqliteDriver() workload.NodeServer {
	return workload.NodeServer{SQLite: workload.SQLiteConfig{LitestreamImage: "litestream/litestream:0.3.13",
		GuardImage: "ployd/ployd-operator:test", ClusterRole: "ployd-sqlite", Endpoint: "http://s3:8333", Bucket: "ployd",
		Region: "us-east-1", AccessKey: "ak", SecretKey: "sk"}}
}

func sqliteInput() workload.Input {
	in := nodeInput() // production: Scaling.HPA is on
	in.Features = workload.Features{SQLite: true, PreDeploy: "npm run migrate"}
	return in
}

func names(cs []corev1.Container) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out
}

func TestSQLiteRender(t *testing.T) {
	in := sqliteInput()
	objs, err := sqliteDriver().Render(in)
	if err != nil {
		t.Fatal(err)
	}
	if find[*appsv1.Deployment](objs) != nil || find[*autoscalingv2.HorizontalPodAutoscaler](objs) != nil {
		t.Fatal("a SQLite app has no Deployment and no HPA")
	}
	sts := find[*appsv1.StatefulSet](objs)
	if sts == nil || *sts.Spec.Replicas != 1 || sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType ||
		sts.Spec.PodManagementPolicy != appsv1.OrderedReadyPodManagement {
		t.Fatalf("one pod, replaced in place: %+v", sts)
	}
	spec := sts.Spec.Template.Spec
	if got := names(spec.InitContainers); !slices.Equal(got, []string{"guard-install", "restore", "litestream", "migrate"}) {
		t.Fatal("init containers", got)
	}
	if !slices.Equal(names(spec.Containers), []string{"app"}) {
		t.Fatal("containers", names(spec.Containers))
	}
	restore, side, mig := spec.InitContainers[1], spec.InitContainers[2], spec.InitContainers[3]
	if !strings.Contains(restore.Command[2], "restore -config /etc/litestream/litestream.yml -if-db-not-exists -if-replica-exists /data/app.db") {
		t.Fatal("restore", restore.Command)
	}
	if side.RestartPolicy == nil || *side.RestartPolicy != corev1.ContainerRestartPolicyAlways || side.Image != "litestream/litestream:0.3.13" {
		t.Fatal("the replicator is a native sidecar on the pinned image", side.RestartPolicy, side.Image)
	}
	if side.StartupProbe == nil || side.ReadinessProbe.HTTPGet.Path != "/leader" {
		t.Fatal("the app starts only once the guard holds the Lease", side.StartupProbe)
	}
	if pre := side.Lifecycle.PreStop; pre == nil || pre.Exec.Command[len(pre.Exec.Command)-2] != "sleep" {
		t.Fatal("preStop waits for the last sync", side.Lifecycle)
	}
	if strings.Join(side.Command, " ") != "/guard/ployd-operator sqlite-guard run --lease env-01jf3vc12b4c6d8e0f2g4h6j8k-sqlite "+
		"--db /data/app.db --addr :9101 --lease-seconds 15 -- litestream replicate -config /etc/litestream/litestream.yml" {
		t.Fatal("guard command", strings.Join(side.Command, " "))
	}
	if mig.Command[2] != "npm run migrate" || mig.Image != digest {
		t.Fatal("pre-deploy runs on the new image, in the pod", mig.Command, mig.Image)
	}
	app := spec.Containers[0]
	if !slices.ContainsFunc(app.Env, func(e corev1.EnvVar) bool { return e.Name == "DATABASE_URL" && e.Value == "file:/data/app.db" }) {
		t.Fatal("DATABASE_URL", app.Env)
	}
	if *spec.AutomountServiceAccountToken || spec.ServiceAccountName != "env-01jf3vc12b4c6d8e0f2g4h6j8k-sqlite" {
		t.Fatal("only the sidecar gets a token (projected)")
	}
	for _, v := range app.VolumeMounts {
		if strings.Contains(v.MountPath, "serviceaccount") {
			t.Fatal("the app container must not see the token")
		}
	}

	sec := find[*corev1.Secret](objs)
	cfg := sec.StringData["litestream.yml"]
	for _, want := range []string{`path: "db/prj_x/env_01jf3vc12b4c6d8e0f2g4h6j8k"`, "sync-interval: 1s", `bucket: "ployd"`, "force-path-style: true"} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("litestream.yml lacks %q:\n%s", want, cfg)
		}
	}
	if _, seeded := sec.StringData["seed.yml"]; seeded {
		t.Fatal("no seed unless asked")
	}
}

func TestSQLiteRestoreSeedAndSleep(t *testing.T) {
	in := sqliteInput()
	in.Features.PreDeploy = ""
	at := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	in.Environment.Spec.DatabaseRestoreTo = &at
	in.Environment.Spec.DatabaseSeedFrom = "env_prod"
	objs, _ := sqliteDriver().Render(in)
	sts := find[*appsv1.StatefulSet](objs)
	script := sts.Spec.Template.Spec.InitContainers[1].Command[2]
	if !strings.Contains(script, "-timestamp 2026-12-01T10:00:00Z") || strings.Contains(script, "-if-replica-exists") {
		t.Fatal("a requested restore targets the time and fails without a replica:", script)
	}
	if sts.Spec.Template.Annotations["ployd.dev/sqlite-restore-to"] != "2026-12-01T10:00:00Z" {
		t.Fatal("the request rolls the pod")
	}
	if len(sts.Spec.Template.Spec.InitContainers) != 3 {
		t.Fatal("no pre-deploy command, no migrate container")
	}
	if !strings.Contains(find[*corev1.Secret](objs).StringData["seed.yml"], `path: "db/prj_x/env_prod"`) {
		t.Fatal("seed config points at production's replica")
	}

	in.Environment.Spec.DatabaseRestoreTo = nil
	objs, _ = sqliteDriver().Render(in)
	script = find[*appsv1.StatefulSet](objs).Spec.Template.Spec.InitContainers[1].Command[2]
	if !strings.Contains(script, "seed.yml") || strings.Index(script, "-if-db-not-exists") > strings.Index(script, "seed.yml") {
		t.Fatal("own replica first, then the seed:", script)
	}

	// A sleeping preview has no pod, and wakes to one.
	objs = sqliteDriver().Sleep(objs)
	if *find[*appsv1.StatefulSet](objs).Spec.Replicas != 0 {
		t.Fatal("sleep")
	}
	objs = sqliteDriver().Wake(objs)
	if *find[*appsv1.StatefulSet](objs).Spec.Replicas != 1 {
		t.Fatal("wake")
	}
}

func TestSQLiteNeedsConfig(t *testing.T) {
	if _, err := (workload.NodeServer{}).Render(sqliteInput()); err == nil {
		t.Fatal("SQLite without Litestream renders")
	}
}

func TestSQLiteReady(t *testing.T) {
	in := sqliteInput()
	objs, _ := sqliteDriver().Render(in)
	sts := find[*appsv1.StatefulSet](objs).DeepCopy()
	sts.Generation = 2
	sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if rd := sqliteDriver().Ready(in, workload.Live{Objects: []client.Object{sts}}); !rd.Ready {
		t.Fatalf("not ready: %+v", rd)
	}
	sts.Status.AvailableReplicas = 0
	crash := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"ployd.dev/release": relID}, Name: "p"},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "restore", RestartCount: 4,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}}
	rd := sqliteDriver().Ready(in, workload.Live{Objects: []client.Object{sts}, Pods: []client.Object{crash}})
	if !rd.Failed || rd.Reason != "crash_loop" {
		t.Fatalf("a failing restore or migration fails the deploy: %+v", rd)
	}
}
