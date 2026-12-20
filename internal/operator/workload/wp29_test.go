// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload_test

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

func workerInput() workload.Input {
	return input(v1alpha1.Workload{Type: v1alpha1.WorkloadWorker,
		Worker: &v1alpha1.WorkerWorkload{Image: digest, Command: []string{"node", "worker.js"}}})
}

func imageInput() workload.Input {
	return input(v1alpha1.Workload{Type: v1alpha1.WorkloadImage,
		Image: &v1alpha1.ImageWorkload{Image: digest, Port: 8080, HealthPath: "/"}})
}

func TestWorkerRender(t *testing.T) {
	in := workerInput()
	objs, err := workload.Worker{}.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 {
		t.Fatalf("%d objects, want only the Deployment", len(objs))
	}
	dep := objs[0].(*appsv1.Deployment)
	c := dep.Spec.Template.Spec.Containers[0]
	if len(c.Ports) != 0 || c.ReadinessProbe != nil || c.LivenessProbe != nil || c.Lifecycle != nil {
		t.Fatalf("a worker has no port, probe or hook: %+v", c)
	}
	if dep.Spec.MinReadySeconds != workload.WorkerMinReadySeconds || *dep.Spec.Replicas != 2 {
		t.Fatalf("minReadySeconds %d replicas %d", dep.Spec.MinReadySeconds, *dep.Spec.Replicas)
	}
	if c.Image != digest || c.Command[0] != "node" {
		t.Fatalf("%+v", c)
	}
	// ployd.toml [worker] replicas wins over the environment's count.
	in.Release.Spec.Workload.Worker.Replicas = 5
	objs, _ = workload.Worker{}.Render(in)
	if n := *objs[0].(*appsv1.Deployment).Spec.Replicas; n != 5 {
		t.Fatalf("replicas %d", n)
	}
	if _, ok := any(workload.Worker{}).(workload.Sleeper); ok {
		t.Fatal("a worker has nothing to wake it: it must not be a Sleeper")
	}
	if _, err := (workload.Worker{}).Render(nodeInput()); err == nil {
		t.Fatal("rendered a node-server release")
	}
}

func TestWorkerReady(t *testing.T) {
	in := workerInput()
	d := workload.Worker{}
	live := func(st appsv1.DeploymentStatus) workload.Live {
		objs, _ := d.Render(in)
		dep := objs[0].(*appsv1.Deployment).DeepCopy()
		dep.Generation, st.ObservedGeneration = 2, 2
		dep.Status = st
		return workload.Live{Objects: []client.Object{dep}}
	}
	if r := d.Ready(in, live(appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2})); r.Ready {
		t.Fatal("ready before the pods were available (minReadySeconds)")
	}
	if r := d.Ready(in, live(appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2})); !r.Ready {
		t.Fatalf("%+v", r)
	}
	r := d.Ready(in, workload.Live{Objects: live(appsv1.DeploymentStatus{Replicas: 3, UpdatedReplicas: 1}).Objects,
		Pods: []client.Object{pod(relID, false, "CrashLoopBackOff", 3)}})
	if !r.Failed || r.Reason != "crash_loop" {
		t.Fatalf("%+v", r)
	}
}

func TestImageRender(t *testing.T) {
	objs, err := workload.Image{}.Render(imageInput())
	if err != nil {
		t.Fatal(err)
	}
	var dep *appsv1.Deployment
	kinds := map[string]bool{}
	for _, o := range objs {
		kinds[o.GetObjectKind().GroupVersionKind().Kind] = true
		if d, ok := o.(*appsv1.Deployment); ok {
			dep = d
		}
	}
	if !kinds["Service"] || !kinds["HTTPRoute"] || dep == nil {
		t.Fatalf("kinds %v", kinds)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	if c.Image != digest || c.Ports[0].ContainerPort != 8080 || c.ReadinessProbe.HTTPGet.Path != "/" {
		t.Fatalf("%+v", c)
	}
	if _, ok := any(workload.Image{}).(workload.Sleeper); !ok {
		t.Fatal("an image app's previews sleep like node-server's")
	}
	if _, err := (workload.Image{}).Render(nodeInput()); err == nil {
		t.Fatal("rendered a node-server release")
	}
}
