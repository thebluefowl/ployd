// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload_test

import (
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/operator/workload/drivertest"
)

const sidecarImage = "docker.io/nginxinc/nginx-unprivileged@sha256:65e3e85dbaed8ba248841d9d58a899b6197106c23cb0ff1a132b7bfe0547e4c0"

func statefulInput() workload.Input {
	return input(v1alpha1.Workload{Type: v1alpha1.WorkloadStateful, Stateful: &v1alpha1.StatefulWorkload{
		Image: digest, Port: 8080, HealthPath: "/healthz", Size: "5Gi", MountPath: "/data"}})
}

func withSidecars(in workload.Input, s ...v1alpha1.Sidecar) workload.Input {
	in.Release.Spec.Workload.Sidecars = s
	return in
}

func proxy() v1alpha1.Sidecar {
	return v1alpha1.Sidecar{Name: "proxy", Image: sidecarImage, Ports: []int32{9000}, Env: []v1alpha1.SidecarEnv{{Name: "A", Value: "b"}}}
}

func TestStatefulConforms(t *testing.T) {
	t.Run("stateful", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.Stateful{}, Input: statefulInput()})
	})
	t.Run("stateful with a sidecar", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.Stateful{}, Input: withSidecars(statefulInput(), proxy())})
	})
	t.Run("node-server with sidecars", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.NodeServer{}, Input: withSidecars(nodeInput(), proxy())})
	})
	t.Run("worker with a sidecar", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.Worker{}, Input: withSidecars(workerInput(), proxy()), Headless: true})
	})
	t.Run("image with a sidecar", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.Image{}, Input: withSidecars(imageInput(), proxy())})
	})
}

func statefulSet(t *testing.T, in workload.Input) *appsv1.StatefulSet {
	t.Helper()
	objs, err := workload.Stateful{}.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if _, ok := o.(*appsv1.Deployment); ok {
			t.Fatal("a stateful app has no Deployment")
		}
	}
	return find[*appsv1.StatefulSet](objs)
}

func TestStatefulRender(t *testing.T) {
	in := statefulInput()
	objs, _ := workload.Stateful{}.Render(in)
	sts := find[*appsv1.StatefulSet](objs)
	if sts == nil || *sts.Spec.Replicas != 1 || sts.Spec.PodManagementPolicy != appsv1.OrderedReadyPodManagement ||
		sts.Spec.UpdateStrategy.Type != appsv1.RollingUpdateStatefulSetStrategyType {
		t.Fatalf("%+v", sts)
	}
	if find[*appsv1.StatefulSet](objs).Spec.ServiceName != in.Environment.Name+workload.HeadlessSuffix {
		t.Fatal("the StatefulSet's governing Service is the headless one")
	}
	var headless, svc bool
	for _, o := range objs {
		if s, ok := o.(*corev1.Service); ok {
			headless = headless || s.Name == in.Environment.Name+workload.HeadlessSuffix && s.Spec.ClusterIP == corev1.ClusterIPNone
			svc = svc || s.Name == in.Environment.Name && s.Spec.ClusterIP == ""
		}
	}
	if !headless || !svc {
		t.Fatal("want a headless Service and the app's Service")
	}
	if len(sts.Spec.VolumeClaimTemplates) != 1 {
		t.Fatalf("%+v", sts.Spec.VolumeClaimTemplates)
	}
	pvc := sts.Spec.VolumeClaimTemplates[0]
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("5Gi")) != 0 || pvc.Spec.StorageClassName != nil ||
		pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce || pvc.Name != workload.VolumeName {
		t.Fatalf("%+v", pvc)
	}
	app := sts.Spec.Template.Spec.Containers[0]
	if len(app.VolumeMounts) != 1 || app.VolumeMounts[0].Name != workload.VolumeName || app.VolumeMounts[0].MountPath != "/data" ||
		app.Image != digest || app.Ports[0].ContainerPort != 8080 {
		t.Fatalf("%+v", app)
	}
	if _, ok := any(workload.Stateful{}).(workload.Sleeper); ok {
		t.Fatal("a stateful app never scales to zero")
	}
	if find[*appsv1.StatefulSet](objs).Spec.Template.Spec.SecurityContext == nil {
		t.Fatal("the restricted pod security context is missing")
	}
	// No HPA even in production, where scaling asks for one.
	for _, o := range objs {
		if o.GetObjectKind().GroupVersionKind().Kind == "HorizontalPodAutoscaler" {
			t.Fatal("rendered an HPA")
		}
	}
	// [stateful] replicas wins over the environment's count; a class is used.
	in.Release.Spec.Workload.Stateful.Replicas = 3
	in.Storage.Class = "fast"
	sts = statefulSet(t, in)
	if *sts.Spec.Replicas != 3 || *sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName != "fast" {
		t.Fatalf("%+v", sts.Spec)
	}
	if _, err := (workload.Stateful{}).Render(nodeInput()); err == nil {
		t.Fatal("rendered a node-server release")
	}
	in.Features.SQLite = true
	if _, err := (workload.Stateful{}).Render(in); !errors.Is(err, workload.ErrStatefulSQLite) {
		t.Fatalf("err %v", err)
	}
}

// Retention: production keeps its volumes when the StatefulSet goes (a
// rollback or a recreated object never loses data); a preview's go with it.
func TestStatefulPVCRetention(t *testing.T) {
	for _, c := range []struct {
		kind v1alpha1.EnvironmentKind
		want appsv1.PersistentVolumeClaimRetentionPolicyType
	}{
		{v1alpha1.EnvironmentProduction, appsv1.RetainPersistentVolumeClaimRetentionPolicyType},
		{v1alpha1.EnvironmentPreview, appsv1.DeletePersistentVolumeClaimRetentionPolicyType},
	} {
		in := statefulInput()
		in.Environment.Spec.Kind = c.kind
		p := statefulSet(t, in).Spec.PersistentVolumeClaimRetentionPolicy
		if p == nil || p.WhenDeleted != c.want || p.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
			t.Fatalf("%s: %+v, want whenDeleted %s", c.kind, p, c.want)
		}
	}
}

func TestStatefulQuotaRefusal(t *testing.T) {
	in := statefulInput()
	in.Storage.Quota = "50Gi"
	if _, err := (workload.Stateful{}).Render(in); err != nil {
		t.Fatalf("a size under the quota: %v", err)
	}
	in.Storage.Quota = "2Gi"
	_, err := workload.Stateful{}.Render(in)
	if !errors.Is(err, workload.ErrOverStorageQuota) || !strings.Contains(err.Error(), "5Gi × 1 replicas exceeds the team storage quota 2Gi") {
		t.Fatalf("err %v", err)
	}
	// The quota counts every replica's volume: 3 × 5Gi > 12Gi, 2 × 5Gi fits.
	in.Storage.Quota = "12Gi"
	in.Release.Spec.Workload.Stateful.Replicas = 3
	if _, err := (workload.Stateful{}).Render(in); !errors.Is(err, workload.ErrOverStorageQuota) {
		t.Fatalf("err %v", err)
	}
	in.Release.Spec.Workload.Stateful.Replicas = 2
	if _, err := (workload.Stateful{}).Render(in); err != nil {
		t.Fatal(err)
	}
}

func TestStatefulReady(t *testing.T) {
	in := statefulInput()
	d := workload.Stateful{}
	live := func(st appsv1.StatefulSetStatus) workload.Live {
		sts := statefulSet(t, in).DeepCopy()
		sts.Generation, st.ObservedGeneration = 2, 2
		sts.Status = st
		return workload.Live{Objects: []client.Object{sts}}
	}
	if r := d.Ready(in, live(appsv1.StatefulSetStatus{Replicas: 1, UpdatedReplicas: 0, ReadyReplicas: 1, AvailableReplicas: 1})); r.Ready {
		t.Fatal("ready before the pod runs the new revision")
	}
	if r := d.Ready(in, live(appsv1.StatefulSetStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1})); !r.Ready {
		t.Fatalf("%+v", r)
	}
	r := d.Ready(in, workload.Live{Objects: live(appsv1.StatefulSetStatus{Replicas: 1, UpdatedReplicas: 1}).Objects,
		Pods: []client.Object{pod(relID, false, "CrashLoopBackOff", 3)}})
	if !r.Failed || r.Reason != "crash_loop" {
		t.Fatalf("%+v", r)
	}
}

func podSpec(t *testing.T, objs []client.Object) corev1.PodSpec {
	t.Helper()
	if d := find[*appsv1.Deployment](objs); d != nil {
		return d.Spec.Template.Spec
	}
	return find[*appsv1.StatefulSet](objs).Spec.Template.Spec
}

// Sidecars: placement, the restricted context and the guardrails.
func TestSidecars(t *testing.T) {
	early := proxy()
	early.Name, early.Ports, early.StartBefore = "early", []int32{9100}, true
	late := v1alpha1.Sidecar{Name: "late", Image: sidecarImage, Command: []string{"sleep", "1"}, CPU: "200m", Memory: "128Mi"}
	for name, c := range map[string]struct {
		d  workload.Driver
		in workload.Input
	}{
		"node-server": {workload.NodeServer{}, nodeInput()},
		"image":       {workload.Image{}, imageInput()},
		"worker":      {workload.Worker{}, workerInput()},
		"stateful":    {workload.Stateful{}, statefulInput()},
	} {
		t.Run(name, func(t *testing.T) {
			objs, err := c.d.Render(withSidecars(c.in, early, late))
			if err != nil {
				t.Fatal(err)
			}
			spec := podSpec(t, objs)
			if len(spec.Containers) != 2 || spec.Containers[0].Name != workload.ContainerName || spec.Containers[1].Name != "late" {
				t.Fatalf("containers %+v", spec.Containers)
			}
			if len(spec.InitContainers) != 1 || spec.InitContainers[0].Name != "early" {
				t.Fatalf("init containers %+v", spec.InitContainers)
			}
			e := spec.InitContainers[0]
			if e.RestartPolicy == nil || *e.RestartPolicy != corev1.ContainerRestartPolicyAlways || e.StartupProbe == nil ||
				e.StartupProbe.TCPSocket.Port.IntValue() != 9100 || e.Ports[0].ContainerPort != 9100 {
				t.Fatalf("a start_before sidecar is a native sidecar ready before the app: %+v", e)
			}
			l := spec.Containers[1]
			if l.RestartPolicy != nil || l.Command[0] != "sleep" || l.Image != sidecarImage ||
				l.Resources.Requests.Cpu().String() != "200m" || l.Resources.Limits.Memory().String() != "128Mi" {
				t.Fatalf("%+v", l)
			}
			for _, sc := range append(spec.InitContainers, spec.Containers...) {
				s := sc.SecurityContext
				if s == nil || s.Privileged != nil || s.AllowPrivilegeEscalation == nil || *s.AllowPrivilegeEscalation ||
					s.RunAsNonRoot == nil || !*s.RunAsNonRoot || len(s.Capabilities.Drop) != 1 || s.Capabilities.Drop[0] != "ALL" ||
					s.SeccompProfile == nil {
					t.Fatalf("%s: not restricted: %+v", sc.Name, s)
				}
			}
			if spec.HostNetwork || spec.HostPID || spec.HostIPC || len(spec.Volumes) != 0 && name != "stateful" || spec.SecurityContext.RunAsNonRoot == nil {
				t.Fatalf("pod %+v", spec)
			}
			for _, v := range spec.Volumes {
				if v.HostPath != nil {
					t.Fatal("host path volume")
				}
			}
		})
	}
	// The sidecars' env arrives, without the app's Secret.
	objs, _ := workload.NodeServer{}.Render(withSidecars(nodeInput(), proxy()))
	if c := podSpec(t, objs).Containers[1]; len(c.EnvFrom) != 0 || c.Env[len(c.Env)-1].Name != "A" {
		t.Fatalf("%+v", c)
	}
}

func TestSidecarGuardrails(t *testing.T) {
	for name, s := range map[string]v1alpha1.Sidecar{
		"main container's name": {Name: workload.ContainerName, Image: sidecarImage},
		"main port":             {Name: "a", Image: sidecarImage, Ports: []int32{8080}},
		"bad cpu":               {Name: "a", Image: sidecarImage, CPU: "lots"},
	} {
		if _, err := (workload.Image{}).Render(withSidecars(imageInput(), s)); !errors.Is(err, workload.ErrBadSidecar) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	two := proxy()
	if _, err := (workload.Image{}).Render(withSidecars(imageInput(), two, two)); !errors.Is(err, workload.ErrBadSidecar) {
		t.Errorf("duplicate sidecar: err %v", err)
	}
}
