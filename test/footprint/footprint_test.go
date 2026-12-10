// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package footprint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const manifests = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: api, namespace: ployd-system}
spec:
  replicas: 2
  template:
    spec:
      containers:
        - name: a
          resources: {requests: {cpu: 100m, memory: 256Mi}}
        - name: b
          resources: {requests: {cpu: "0.05", memory: 64M}}
---
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: agent, namespace: obs}
spec:
  template:
    spec:
      containers:
        - name: a
          resources: {requests: {cpu: 10m, memory: 32Mi}}
---
apiVersion: batch/v1
kind: Job
metadata: {name: once}
spec:
  template:
    spec:
      containers:
        - name: a
          resources: {requests: {cpu: "4", memory: 4Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: hooked
  annotations: {helm.sh/hook: pre-install}
spec:
  template:
    spec:
      containers:
        - name: a
          resources: {requests: {cpu: "4"}}
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: ployd-pg, namespace: ployd-system}
spec:
  instances: 3
  resources: {requests: {cpu: 250m, memory: 512Mi}}
---
apiVersion: cluster.x-k8s.io/v1beta1
kind: Cluster
metadata: {name: not-postgres}
---
apiVersion: v1
kind: Service
metadata: {name: api}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: db}
spec:
  template:
    spec:
      initContainers:
        - name: big-init
          resources: {requests: {cpu: "1", memory: 1Gi}}
      containers:
        - name: a
          resources: {requests: {cpu: 100m, memory: 100Mi}}
`

func TestRendered(t *testing.T) {
	f, err := Rendered(strings.NewReader(manifests), 3)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Component{}
	for _, c := range f.Components {
		got[c.Name] = c
	}
	// 64M = 61.04 MiB, rounded up to 62 per container.
	want := map[string]Component{
		"ployd-system/deployment/api":   {Replicas: 2, Requests: Requests{CPUMilli: 300, MemoryMi: 2 * (256 + 62)}},
		"obs/daemonset/agent":           {Replicas: 3, Requests: Requests{CPUMilli: 30, MemoryMi: 96}},
		"ployd-system/cluster/ployd-pg": {Replicas: 3, Requests: Requests{CPUMilli: 750, MemoryMi: 1536}},
		"statefulset/db":                {Replicas: 1, Requests: Requests{CPUMilli: 1000, MemoryMi: 1024}},
	}
	if len(got) != len(want) {
		t.Fatalf("components %v, want %v", got, want)
	}
	for name, w := range want {
		g, ok := got[name]
		if !ok || g.Replicas != w.Replicas || g.Requests != w.Requests {
			t.Errorf("%s = %+v, want %+v", name, g, w)
		}
	}
	if want := (Requests{CPUMilli: 2080, MemoryMi: 636 + 96 + 1536 + 1024}); f.Total != want {
		t.Errorf("total %v, want %v", f.Total, want)
	}
}

func TestPodRequests(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	req := func(cpu, mem string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU:    mustQ(t, cpu),
			corev1.ResourceMemory: mustQ(t, mem),
		}}
	}
	spec := corev1.PodSpec{
		InitContainers: []corev1.Container{
			{Name: "sidecar", RestartPolicy: &always, Resources: req("10m", "32Mi")},
			{Name: "init", Resources: req("50m", "512Mi")},
		},
		Containers: []corev1.Container{{Name: "app", Resources: req("100m", "128Mi")}},
		Overhead:   corev1.ResourceList{corev1.ResourceCPU: mustQ(t, "5m")},
	}
	// CPU: containers+sidecar 110m beats init+sidecar 60m; memory: init
	// 512+32 beats 160; plus 5m overhead.
	if got, want := PodRequests(spec), (Requests{CPUMilli: 115, MemoryMi: 544}); got != want {
		t.Errorf("PodRequests = %v, want %v", got, want)
	}
}

func TestLive(t *testing.T) {
	list := `{"items":[
	 {"metadata":{"namespace":"ployd-system","name":"api-1","labels":{"app":"api"}},
	  "spec":{"containers":[{"name":"a","resources":{"requests":{"cpu":"100m","memory":"256Mi"}}}]},
	  "status":{"phase":"Running"}},
	 {"metadata":{"namespace":"ployd-system","name":"fake","labels":{"app.kubernetes.io/component":"fake-github"}},
	  "spec":{"containers":[{"name":"a","resources":{"requests":{"cpu":"10m"}}}]},
	  "status":{"phase":"Running"}},
	 {"metadata":{"namespace":"ployd-system","name":"bucket-job"},
	  "spec":{"containers":[{"name":"a","resources":{"requests":{"cpu":"1"}}}]},
	  "status":{"phase":"Succeeded"}},
	 {"metadata":{"namespace":"seaweedfs","name":"sw"},
	  "spec":{"containers":[{"name":"a","resources":{"requests":{"cpu":"100m","memory":"256Mi"}}}]},
	  "status":{"phase":"Pending"}}
	]}`
	f, err := Live([]byte(list), func(p corev1.Pod) bool {
		return p.Labels["app.kubernetes.io/component"] == "fake-github"
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Components) != 2 || f.Components[0].Name != "ployd-system" || f.Components[0].Replicas != 1 {
		t.Fatalf("components %+v", f.Components)
	}
	if want := (Requests{CPUMilli: 200, MemoryMi: 512}); f.Total != want {
		t.Errorf("total %v, want %v", f.Total, want)
	}
}

func TestPrereqsEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.env")
	if err := os.WriteFile(path, []byte(`
# comment
INSTALL_SEAWEEDFS=0
INSTALL_CERT_MANAGER=1
OBSERVABILITY="lite"
EG_CONTROLLER_CPU=100m
EG_CONTROLLER_MEMORY=128Mi
ENVOY_PROXY_REPLICAS=2
ENVOY_PROXY_CPU=100m
ENVOY_PROXY_MEMORY=128Mi
CM_CONTROLLER_CPU=50m
CM_CONTROLLER_MEMORY=64Mi
SEAWEEDFS_CPU=100m
SEAWEEDFS_MEMORY=256Mi
SEAWEEDFS_STORAGE=20Gi
LOKI_CPU=100m
LOKI_MEMORY=256Mi
`), 0o644); err != nil {
		t.Fatal(err)
	}
	env, err := Env(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Prereqs(env)
	if err != nil {
		t.Fatal(err)
	}
	// EG 100m + Envoy 2x100m + CM 50m + Loki 100m; SeaweedFS is off.
	if want := (Requests{CPUMilli: 450, MemoryMi: 128 + 256 + 64 + 256}); f.Total != want {
		t.Errorf("total %v, want %v\n%s", f.Total, want, Table(f))
	}
	env["OBSERVABILITY"] = "off"
	env["INSTALL_ENVOY_GATEWAY"] = "0"
	f, _ = Prereqs(env)
	if want := (Requests{CPUMilli: 50, MemoryMi: 64}); f.Total != want {
		t.Errorf("with observability off and no Envoy Gateway: %v, want %v", f.Total, want)
	}
	// The barman-cloud plugin is counted unless INSTALL_BARMAN_PLUGIN=0.
	env["BARMAN_PLUGIN_CPU"], env["BARMAN_PLUGIN_MEMORY"] = "20m", "64Mi"
	if f, _ = Prereqs(env); f.Total != (Requests{CPUMilli: 70, MemoryMi: 128}) {
		t.Errorf("with the barman-cloud plugin: %v", f.Total)
	}
	env["INSTALL_BARMAN_PLUGIN"] = "0"
	if f, _ = Prereqs(env); f.Total != (Requests{CPUMilli: 50, MemoryMi: 64}) {
		t.Errorf("with INSTALL_BARMAN_PLUGIN=0: %v", f.Total)
	}
	if _, err := Env(filepath.Join(dir, "missing.env")); err == nil {
		t.Error("a missing env file must fail")
	}
}

func TestWithin(t *testing.T) {
	base := Requests{CPUMilli: 1000, MemoryMi: 1000}
	if over := (Requests{CPUMilli: 1100, MemoryMi: 1100}).Within(base, 0.10); len(over) != 0 {
		t.Errorf("10%% growth must pass: %v", over)
	}
	if over := (Requests{CPUMilli: 1101, MemoryMi: 900}).Within(base, 0.10); len(over) != 1 || !strings.HasPrefix(over[0], "CPU") {
		t.Errorf("CPU growth of 10.1%% must fail alone: %v", over)
	}
	if over := (Requests{CPUMilli: 10, MemoryMi: 1001}).Within(base, 0); len(over) != 1 {
		t.Errorf("memory over a hard limit must fail: %v", over)
	}
}

func mustQ(t *testing.T, s string) resource.Quantity {
	t.Helper()
	q, err := resource.ParseQuantity(s)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// Backups on (w6bak): the barman-cloud sidecar of the ObjectStore a
// Cluster's plugin names is added to each instance, whichever document
// comes first; a Cluster without the plugin gets none.
func TestRenderedBarmanSidecar(t *testing.T) {
	const docs = `
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: ployd-pg, namespace: ployd-system}
spec:
  instances: 2
  resources: {requests: {cpu: 250m, memory: 512Mi}}
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      isWALArchiver: true
      parameters: {barmanObjectName: ployd-pg-backup, serverName: ployd-pg}
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: other, namespace: ployd-system}
spec:
  instances: 1
  resources: {requests: {cpu: 100m, memory: 100Mi}}
---
apiVersion: barmancloud.cnpg.io/v1
kind: ObjectStore
metadata: {name: ployd-pg-backup, namespace: ployd-system}
spec:
  instanceSidecarConfiguration:
    resources: {requests: {cpu: 50m, memory: 128Mi}, limits: {memory: 1Gi}}
`
	f, err := Rendered(strings.NewReader(docs), 3)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Component{}
	for _, c := range f.Components {
		got[c.Name] = c
	}
	if c := got["ployd-system/cluster/ployd-pg"]; c.Replicas != 2 || c.Requests != (Requests{CPUMilli: 600, MemoryMi: 1280}) {
		t.Errorf("ployd-pg with its sidecar = %+v", c)
	}
	if c := got["ployd-system/cluster/other"]; c.Requests != (Requests{CPUMilli: 100, MemoryMi: 100}) {
		t.Errorf("a Cluster without the plugin = %+v", c)
	}
	if len(got) != 2 {
		t.Errorf("components %v (the ObjectStore is not a workload)", got)
	}
}
