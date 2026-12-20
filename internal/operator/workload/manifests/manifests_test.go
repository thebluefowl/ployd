// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package manifests_test

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/bundle"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/operator/workload/drivertest"
	"github.com/thebluefowl/ployd/internal/operator/workload/helm"
	"github.com/thebluefowl/ployd/internal/operator/workload/manifests"
)

const (
	envID = "env_01jf3vc12b4c6d8e0f2g4h6j8k"
	relID = "rel_01jf3vc12b4c6d8e0f2g4h6j8k"
	ns    = "ployd-t-acme"
)

const doc = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels: {ployd.dev/team: someone-else, mine: kept}
spec:
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web, ployd.dev/environment: other}}
    spec:
      containers: [{name: web, image: "r.io/web@sha256:00"}]
---
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  selector: {app: web}
  ports: [{port: 80, targetPort: 8080}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: cfg, namespace: ployd-t-acme}
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: tick}
spec:
  schedule: "* * * * *"
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: Never
          containers: [{name: c, image: "r.io/web@sha256:00"}]
`

func input(typ v1alpha1.WorkloadType, data string, expose bool) workload.Input {
	b := &v1alpha1.BundleWorkload{BundleKey: bundle.Key(bundle.Digest([]byte(data))), Digest: bundle.Digest([]byte(data))}
	if expose {
		b.Expose = &v1alpha1.BundleExpose{Service: "web", Port: 80}
	}
	w := v1alpha1.Workload{Type: typ}
	if typ == v1alpha1.WorkloadHelm {
		w.Helm = b
	} else {
		w.Manifests = b
	}
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "env-01jf3vc12b4c6d8e0f2g4h6j8k"},
		Spec: v1alpha1.EnvironmentSpec{ID: envID, Kind: v1alpha1.EnvironmentProduction, Hostnames: []string{"web.apps.test"}}}
	rel := &v1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "rel-01jf3vc12b4c6d8e0f2g4h6j8k"},
		Spec: v1alpha1.ReleaseSpec{ID: relID, Workload: w}}
	return workload.Input{Environment: env, Release: rel, TeamID: "team_x", ProjectID: "prj_x", Bundle: []byte(data),
		EnvSecret: "env-x-env", EnvHash: "h1",
		Route: &workload.Route{Hostnames: []string{"web.apps.test"},
			Parents: []workload.ParentRef{{Namespace: "ployd-system", Name: "ployd", SectionName: "https"}}}}
}

func TestDriversConform(t *testing.T) {
	t.Run("manifests", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: manifests.Driver{}, Input: input(v1alpha1.WorkloadManifests, doc, true)})
	})
	t.Run("helm", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: helm.New(0), Input: input(v1alpha1.WorkloadHelm, doc, true)})
	})
}

func find(objs []client.Object, kind, name string) *unstructured.Unstructured {
	for _, o := range objs {
		if u := o.(*unstructured.Unstructured); u.GetKind() == kind && u.GetName() == name {
			return u
		}
	}
	return nil
}

func TestRenderEnforcesPloydMetadata(t *testing.T) {
	in := input(v1alpha1.WorkloadManifests, doc, true)
	objs, err := manifests.Driver{}.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 5 {
		t.Fatalf("%d objects, want the four of the bundle and the route", len(objs))
	}
	for _, o := range objs {
		if o.GetNamespace() != ns {
			t.Errorf("%s %s in namespace %q", o.GetObjectKind().GroupVersionKind().Kind, o.GetName(), o.GetNamespace())
		}
		l := o.GetLabels()
		if l[v1alpha1.LabelTeam] != "team_x" || l[v1alpha1.LabelProject] != "prj_x" || l[v1alpha1.LabelEnvironment] != envID ||
			(l[v1alpha1.LabelRelease] != relID && o.GetObjectKind().GroupVersionKind().Kind != "HTTPRoute") || l[v1alpha1.LabelManagedBy] != v1alpha1.ManagedByValue {
			t.Errorf("%s labels %v", o.GetName(), l)
		}
	}
	dep := find(objs, "Deployment", "web")
	if l := dep.GetLabels(); l["mine"] != "kept" || l[v1alpha1.LabelBundle] != "true" || dep.GetAnnotations()[v1alpha1.AnnotationBundleDigest] != in.Release.Spec.Workload.Manifests.Digest {
		t.Fatalf("labels %v annotations %v", l, dep.GetAnnotations())
	}
	var d appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(dep.Object, &d); err != nil {
		t.Fatal(err)
	}
	tl := d.Spec.Template.Labels
	if tl["app"] != "web" || tl[v1alpha1.LabelEnvironment] != envID || tl[v1alpha1.LabelRelease] != relID || d.Spec.Template.Annotations[workload.AnnotationEnvHash] != "h1" {
		t.Fatalf("pod labels %v annotations %v", tl, d.Spec.Template.Annotations)
	}
	if ef := d.Spec.Template.Spec.Containers[0].EnvFrom; len(ef) != 1 || ef[0].SecretRef.Name != "env-x-env" {
		t.Fatalf("envFrom %v", ef)
	}
	cj := find(objs, "CronJob", "tick")
	if v, _, _ := unstructured.NestedString(cj.Object, "spec", "jobTemplate", "spec", "template", "metadata", "labels", v1alpha1.LabelEnvironment); v != envID {
		t.Fatalf("cronjob pod labels %v", cj.Object["spec"])
	}
	route := find(objs, "HTTPRoute", in.Environment.Name)
	if route == nil || !strings.Contains(string(mustJSON(t, route)), `"name":"web"`) {
		t.Fatalf("route %v", route)
	}
	// Without a route nothing exposes; a bundle with no exposed Service has none.
	if eps := (manifests.Driver{}).Endpoints(input(v1alpha1.WorkloadManifests, doc, false)); eps != nil {
		t.Fatalf("endpoints %v", eps)
	}
	if objs, _ := (manifests.Driver{}).Render(input(v1alpha1.WorkloadManifests, doc, false)); find(objs, "HTTPRoute", in.Environment.Name) != nil {
		t.Fatal("route without expose")
	}
}

func mustJSON(t *testing.T, u *unstructured.Unstructured) []byte {
	b, err := u.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRenderGuardrails(t *testing.T) {
	cm := func(extra string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a" + extra + "}\n"
	}
	for name, c := range map[string]struct {
		doc  string
		want string
		mod  func(*workload.Input)
	}{
		"namespace escape":  {cm(", namespace: kube-system"), "not the team namespace", nil},
		"cluster-scoped":    {"apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata: {name: a}\n", "not allowed", nil},
		"secret":            {"apiVersion: v1\nkind: Secret\nmetadata: {name: a}\n", "Secret", nil},
		"privileged pod":    {"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: a}\nspec:\n  template:\n    spec:\n      containers: [{name: c, securityContext: {privileged: true}}]\n", "privileged", nil},
		"host network":      {"apiVersion: apps/v1\nkind: StatefulSet\nmetadata: {name: a}\nspec:\n  template:\n    spec: {hostNetwork: true}\n", "hostNetwork", nil},
		"empty":             {"", "no bundle", func(in *workload.Input) { in.Bundle = nil }},
		"preview":           {cm(""), "production only", func(in *workload.Input) { in.Environment.Spec.Kind = v1alpha1.EnvironmentPreview }},
		"protected":         {cm(""), "protected", func(in *workload.Input) { in.Environment.Spec.Protected = true }},
		"exposed port gone": {cm(""), "no port 80", nil},
		"tampered":          {cm(""), "digest", func(in *workload.Input) { in.Bundle = []byte(cm(", labels: {x: y}")) }},
	} {
		t.Run(name, func(t *testing.T) {
			in := input(v1alpha1.WorkloadManifests, c.doc, true)
			if c.mod != nil {
				c.mod(&in)
			}
			_, err := manifests.Driver{}.Render(in)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(c.want)) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
	if _, err := (manifests.Driver{}).Render(input(v1alpha1.WorkloadHelm, doc, true)); err == nil {
		t.Fatal("manifests rendered a helm release")
	}
}

func TestPruneKinds(t *testing.T) {
	var d workload.Driver = manifests.Driver{}
	if _, ok := d.(workload.Pruner); !ok {
		t.Fatal("not a Pruner")
	}
	for _, k := range (manifests.Driver{}).PruneKinds() {
		if _, ok := k.(*corev1.Secret); ok {
			t.Fatal("Secrets are not part of a bundle")
		}
	}
}

func dep(release string, gen, obs int64, replicas, updated, ready, avail int32, failed bool) *unstructured.Unstructured {
	d := appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "web", Generation: gen},
		Spec:       appsv1.DeploymentSpec{Replicas: new(int32(2))},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: obs, Replicas: replicas, UpdatedReplicas: updated, ReadyReplicas: ready, AvailableReplicas: avail}}
	d.Spec.Template.Labels = map[string]string{v1alpha1.LabelRelease: release}
	if failed {
		d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded", Message: "took too long"}}
	}
	m, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&d)
	return &unstructured.Unstructured{Object: m}
}

func TestReady(t *testing.T) {
	d := manifests.Driver{}
	in := input(v1alpha1.WorkloadManifests, doc, true)
	live := func(o ...client.Object) workload.Live { return workload.Live{Objects: o} }
	cm := &unstructured.Unstructured{Object: map[string]any{"kind": "ConfigMap"}}
	for name, c := range map[string]struct {
		l             workload.Live
		ready, failed bool
		reason        string
	}{
		"nothing to roll out": {live(cm), true, false, ""},
		"nothing live":        {workload.Live{}, true, false, ""},
		"rolled out":          {live(dep(relID, 2, 2, 2, 2, 2, 2, false), cm), true, false, ""},
		"old release":         {live(dep("rel_old", 2, 2, 2, 2, 2, 2, false)), false, false, ""},
		"not observed":        {live(dep(relID, 3, 2, 2, 2, 2, 2, false)), false, false, ""},
		"half rolled":         {live(dep(relID, 2, 2, 3, 1, 1, 1, false)), false, false, ""},
		"old pods remain":     {live(dep(relID, 2, 2, 3, 2, 2, 2, false)), false, false, ""},
		"not available yet":   {live(dep(relID, 2, 2, 2, 2, 2, 1, false)), false, false, ""},
		"deadline":            {live(dep(relID, 2, 2, 2, 1, 0, 0, true)), false, true, "readiness_timeout"},
		"nil live object":     {live(nil, dep(relID, 2, 2, 2, 2, 2, 2, false)), true, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := d.Ready(in, c.l)
			if r.Ready != c.ready || r.Failed != c.failed || r.Reason != c.reason {
				t.Fatalf("%+v", r)
			}
		})
	}
	crash := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Labels: map[string]string{v1alpha1.LabelRelease: relID}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{RestartCount: 3,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}}
	l := live(dep(relID, 2, 2, 2, 1, 0, 0, false))
	l.Pods = []client.Object{crash}
	if r := d.Ready(in, l); !r.Failed || r.Reason != "crash_loop" {
		t.Fatalf("%+v", r)
	}
}
