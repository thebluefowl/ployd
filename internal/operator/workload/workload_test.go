// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/internal/operator/workload/drivertest"
)

const (
	envID  = "env_01jf3vc12b4c6d8e0f2g4h6j8k"
	relID  = "rel_01jf3vc12b4c6d8e0f2g4h6j8k"
	ns     = "ployd-t-acme"
	digest = "ployd-registry.ployd-system:5000/acme/web@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func input(w v1alpha1.Workload) workload.Input {
	env := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "env-01jf3vc12b4c6d8e0f2g4h6j8k"},
		Spec: v1alpha1.EnvironmentSpec{ID: envID, Kind: v1alpha1.EnvironmentProduction, Hostnames: []string{"web.apps.test"}}}
	rel := &v1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "rel-01jf3vc12b4c6d8e0f2g4h6j8k"},
		Spec: v1alpha1.ReleaseSpec{ID: relID, Workload: w}}
	return workload.Input{Environment: env, Release: rel, TeamID: "team_x", ProjectID: "prj_x", MemoryMiB: 256,
		Scaling: workload.Scaling{Min: 2, Max: 4, HPA: true},
		Route: &workload.Route{Hostnames: []string{"web.apps.test"},
			Parents: []workload.ParentRef{{Namespace: "ployd-system", Name: "ployd", SectionName: "https"}}}}
}

func nodeInput() workload.Input {
	return input(v1alpha1.Workload{Type: v1alpha1.WorkloadNodeServer,
		NodeServer: &v1alpha1.NodeServerWorkload{Image: digest, Port: 8080, HealthPath: "/healthz"}})
}

func spa() workload.SPA {
	return workload.SPA{EdgeNamespace: "ployd-system", EdgeService: "ployd-edge", EdgePort: 80}
}

func TestDriversConform(t *testing.T) {
	t.Run("spa", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: spa(), Input: input(v1alpha1.Workload{Type: v1alpha1.WorkloadSPA,
			SPA: &v1alpha1.SPAWorkload{ManifestKey: "manifests/" + relID + ".json"}})})
	})
	t.Run("node-server", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.NodeServer{}, Input: nodeInput()})
	})
	t.Run("worker", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.Worker{}, Input: workerInput(), Headless: true})
	})
	t.Run("image", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: workload.Image{}, Input: imageInput()})
	})
	t.Run("node-server with SQLite", func(t *testing.T) {
		drivertest.Run(t, drivertest.Case{Driver: sqliteDriver(), Input: sqliteInput()})
	})
}

func TestRegistry(t *testing.T) {
	r, err := workload.NewRegistry(spa(), workload.NodeServer{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Types(), []v1alpha1.WorkloadType{"node-server", "spa"}) {
		t.Fatal(r.Types())
	}
	if _, err := workload.NewRegistry(spa(), spa()); err == nil {
		t.Fatal("duplicate driver accepted")
	}
}

func find[T client.Object](objs []client.Object) T {
	var zero T
	for _, o := range objs {
		if v, ok := o.(T); ok {
			return v
		}
	}
	return zero
}

func TestSPARendersEdgeRoute(t *testing.T) {
	in := input(v1alpha1.Workload{Type: v1alpha1.WorkloadSPA, SPA: &v1alpha1.SPAWorkload{ManifestKey: "manifests/x.json"}})
	objs, err := spa().Render(in)
	if err != nil || len(objs) != 2 {
		t.Fatalf("%v %v", objs, err)
	}
	grant := objs[0].(*unstructured.Unstructured)
	if grant.GetNamespace() != "ployd-system" || grant.GetName() != "edge-from-"+ns {
		t.Fatal(grant.GetNamespace(), grant.GetName())
	}
	route := objs[1].(*unstructured.Unstructured)
	refs, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	b := refs[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)
	if b["namespace"] != "ployd-system" || b["name"] != "ployd-edge" || b["port"] != int64(80) {
		t.Fatal(b)
	}
	if !spa().Ready(in, workload.Live{}).Ready {
		t.Fatal("an SPA with a manifest is ready")
	}
}

func TestNodeServerRender(t *testing.T) {
	in := nodeInput()
	in.EnvSecret, in.EnvHash = "env-x", "h1"
	objs, err := workload.NodeServer{}.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	dep := find[*appsv1.Deployment](objs)
	svc := find[*corev1.Service](objs)
	hpa := find[*autoscalingv2.HorizontalPodAutoscaler](objs)
	if dep == nil || svc == nil || hpa == nil {
		t.Fatalf("missing objects: %v", objs)
	}
	c := dep.Spec.Template.Spec.Containers[0]
	switch {
	case c.Image != digest:
		t.Fatal("image", c.Image)
	case dep.Spec.Replicas != nil:
		t.Fatal("replicas must be left to the HPA")
	case dep.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal != 0:
		t.Fatal("maxUnavailable must be 0: a failed rollout keeps the old pods")
	case c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != "/healthz":
		t.Fatal("readiness", c.ReadinessProbe)
	case *dep.Spec.Template.Spec.TerminationGracePeriodSeconds != 30:
		t.Fatal("grace", *dep.Spec.Template.Spec.TerminationGracePeriodSeconds)
	case *dep.Spec.Template.Spec.AutomountServiceAccountToken:
		t.Fatal("no service account token in app pods")
	case c.EnvFrom[0].SecretRef.Name != "env-x" || dep.Spec.Template.Annotations[workload.AnnotationEnvHash] != "h1":
		t.Fatal("env secret", c.EnvFrom, dep.Spec.Template.Annotations)
	case c.Env[0].Name != "PORT" || c.Env[0].Value != "8080" || c.Ports[0].ContainerPort != 8080:
		t.Fatal("port", c.Env, c.Ports)
	case c.Resources.Limits.Memory().Value() != 256<<20:
		t.Fatal("memory", c.Resources.Limits)
	case dep.Spec.Template.Labels[v1alpha1.LabelRelease] != relID || dep.Spec.Selector.MatchLabels[v1alpha1.LabelRelease] != "":
		t.Fatal("the pods carry the release, the selector does not", dep.Spec.Selector)
	case svc.Spec.Ports[0].Port != 80 || svc.Spec.Ports[0].TargetPort.IntVal != 8080:
		t.Fatal("service", svc.Spec.Ports)
	case *hpa.Spec.MinReplicas != 2 || hpa.Spec.MaxReplicas != 4:
		t.Fatal("hpa", hpa.Spec)
	}
	route := find[*unstructured.Unstructured](objs)
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	b := rules[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)
	if _, cross := b["namespace"]; cross || b["name"] != in.Environment.Name || b["port"] != int64(80) {
		t.Fatal("the route goes straight to the app Service:", b)
	}
}

// An external Secret is read after the env Secret, and a rotated value
// (another hash) changes the pod template, so the pods roll.
func TestNodeServerExternalSecret(t *testing.T) {
	template := func(hash string) corev1.PodTemplateSpec {
		in := nodeInput()
		in.EnvSecret, in.EnvHash, in.ExternalSecret, in.ExternalHash = "env-x", "h1", "env-x-ext", hash
		objs, err := workload.NodeServer{}.Render(in)
		if err != nil {
			t.Fatal(err)
		}
		return find[*appsv1.Deployment](objs).Spec.Template
	}
	a, same, rotated := template("e1"), template("e1"), template("e2")
	from := a.Spec.Containers[0].EnvFrom
	if len(from) != 2 || from[0].SecretRef.Name != "env-x" || from[1].SecretRef.Name != "env-x-ext" ||
		a.Annotations[workload.AnnotationExternalEnvHash] != "e1" {
		t.Fatal(from, a.Annotations)
	}
	if !equality.Semantic.DeepEqual(a, same) || equality.Semantic.DeepEqual(a, rotated) {
		t.Fatal("the template changes with the external hash and only with it")
	}
}

func TestNodeServerVariants(t *testing.T) {
	grace := int64(90)
	in := nodeInput()
	in.Release.Spec.Workload.NodeServer.HealthPath = ""
	in.Release.Spec.Workload.NodeServer.TerminationGracePeriodSeconds = &grace
	in.Release.Spec.Workload.NodeServer.RouteTimeoutSeconds = 120
	objs, _ := workload.NodeServer{}.Render(in)
	dep := find[*appsv1.Deployment](objs)
	if dep.Spec.Template.Spec.Containers[0].ReadinessProbe.TCPSocket == nil {
		t.Fatal("no health path means a TCP check")
	}
	if *dep.Spec.Template.Spec.TerminationGracePeriodSeconds != 90 {
		t.Fatal("grace from the release")
	}
	route := find[*unstructured.Unstructured](objs)
	to, _, _ := unstructured.NestedString(route.Object["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any), "timeouts", "request")
	if to != "120s" {
		t.Fatal("route timeout", to)
	}
	// WP-16: the preStop hook drains pending waitUntil work within the
	// grace period, and the route drops a client's own geo header.
	pre := dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop
	if pre == nil || pre.Exec == nil || pre.Exec.Command[0] != "node" || !strings.Contains(pre.Exec.Command[2], "/__ployd/inflight") ||
		!strings.Contains(pre.Exec.Command[2], "start + 87 * 1000") {
		t.Fatal("preStop drain", pre)
	}
	filters, _, _ := unstructured.NestedSlice(route.Object["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any), "filters")
	if len(filters) != 1 || fmt.Sprint(filters[0]) != "map[requestHeaderModifier:map[remove:[x-ployd-ip-country]] type:RequestHeaderModifier]" {
		t.Fatal("route filters", filters)
	}

	in = nodeInput()
	in.Scaling = workload.Scaling{Min: 1, Max: 1}
	objs, _ = workload.NodeServer{}.Render(in)
	if find[*autoscalingv2.HorizontalPodAutoscaler](objs) != nil || *find[*appsv1.Deployment](objs).Spec.Replicas != 1 {
		t.Fatal("a preview: one pod, no HPA")
	}

	in.Release.Spec.Workload.NodeServer = nil
	if _, err := (workload.NodeServer{}).Render(in); err == nil {
		t.Fatal("a release without an image renders")
	}
}

func liveDep(in workload.Input, replicas int32, st appsv1.DeploymentStatus) *appsv1.Deployment {
	objs, _ := workload.NodeServer{}.Render(in)
	d := find[*appsv1.Deployment](objs).DeepCopy()
	d.Spec.Replicas = &replicas
	d.Generation, st.ObservedGeneration = 2, 2
	d.Status = st
	return d
}

func pod(rel string, ready bool, waiting string, restarts int32) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p-" + rel, Labels: map[string]string{v1alpha1.LabelRelease: rel}}}
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: st}}
	cs := corev1.ContainerStatus{Name: "app", RestartCount: restarts}
	if waiting != "" {
		cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: waiting}
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, Message: "boom\nError: listen failed\n"}
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
	return p
}

func TestNodeServerReady(t *testing.T) {
	d := workload.NodeServer{}
	in := nodeInput()
	other := "rel_01jf3vc12b4c6d8e0f2g4h6j8z"
	cases := []struct {
		name  string
		live  workload.Live
		ready bool
		fail  string
	}{
		{"nothing", workload.Live{}, false, ""},
		{"rolling", workload.Live{Objects: []client.Object{liveDep(in, 2, appsv1.DeploymentStatus{Replicas: 3, UpdatedReplicas: 1,
			AvailableReplicas: 2, ReadyReplicas: 2})}, Pods: []client.Object{pod(relID, false, "", 0), pod(other, true, "", 0)}}, false, ""},
		{"done", workload.Live{Objects: []client.Object{liveDep(in, 2, appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 2,
			AvailableReplicas: 2, ReadyReplicas: 2})}}, true, ""},
		{"crash loop", workload.Live{Objects: []client.Object{liveDep(in, 2, appsv1.DeploymentStatus{Replicas: 3, UpdatedReplicas: 1,
			AvailableReplicas: 2})}, Pods: []client.Object{pod(relID, false, "CrashLoopBackOff", 3)}}, false, "crash_loop"},
		{"old pod crash-looping is not ours", workload.Live{Objects: []client.Object{liveDep(in, 2, appsv1.DeploymentStatus{Replicas: 3,
			UpdatedReplicas: 1})}, Pods: []client.Object{pod(other, false, "CrashLoopBackOff", 9)}}, false, ""},
		{"deadline", workload.Live{Objects: []client.Object{liveDep(in, 2, appsv1.DeploymentStatus{Replicas: 3, UpdatedReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
				Reason: "ProgressDeadlineExceeded", Message: "timed out"}}})}}, false, "readiness_timeout"},
		{"asleep", workload.Live{Objects: []client.Object{liveDep(in, 0, appsv1.DeploymentStatus{})}}, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := d.Ready(in, c.live)
			if r.Ready != c.ready || r.Reason != c.fail || r.Failed != (c.fail != "") {
				t.Fatalf("%+v", r)
			}
			if c.fail == "crash_loop" && !strings.Contains(r.Message, "listen failed") {
				t.Fatal(r.Message)
			}
		})
	}
	// Another release's Deployment (the old one still rendered) is not ready.
	dep := liveDep(in, 1, appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1})
	dep.Spec.Template.Labels[v1alpha1.LabelRelease] = other
	if d.Ready(in, workload.Live{Objects: []client.Object{dep}}).Ready {
		t.Fatal("ready on another release")
	}
}

func TestHooksDefaultNoop(t *testing.T) {
	done, err := workload.Hooks{}.RunPreDeploy(t.Context(), nodeInput())
	if !done || err != nil {
		t.Fatal(done, err)
	}
}

func TestNetworkPolicies(t *testing.T) {
	pols := workload.NetworkRules{IngressNamespaces: []string{"envoy-gateway-system", "ployd-system"}}.NetworkPolicies(ns, "team_x")
	if len(pols) != 2 || pols[0].Name != workload.PolicyDefaultDeny || len(pols[0].Spec.Ingress)+len(pols[0].Spec.Egress) != 0 ||
		len(pols[0].Spec.PolicyTypes) != 2 {
		t.Fatal("default deny", pols[0].Spec)
	}
	allow := pols[1].Spec
	var from []string
	for _, p := range allow.Ingress[0].From {
		if p.NamespaceSelector != nil {
			from = append(from, p.NamespaceSelector.MatchLabels[corev1.LabelMetadataName])
		}
	}
	if !slices.Equal(from, []string{"envoy-gateway-system", "ployd-system"}) {
		t.Fatal("ingress from", from)
	}
	internet := allow.Egress[2].To[0].IPBlock
	for _, c := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"} {
		if !slices.Contains(internet.Except, c) {
			t.Errorf("internet egress does not exclude %s", c)
		}
	}
	if internet.CIDR != "0.0.0.0/0" || allow.Egress[2].To[1].IPBlock.CIDR != "::/0" {
		t.Fatal(allow.Egress[2])
	}
	if allow.Egress[0].To[0].NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != "kube-system" {
		t.Fatal("dns", allow.Egress[0])
	}
}

// WP-15: a node-server release with static mounts gets an HTTPRoute rule
// sending /_next/static/ (prefix) and each public file (exact) to the
// ployd-edge Service, beside the app's rule, plus the team's
// ReferenceGrant; without an edge Service or mounts nothing changes.
func TestNodeServerStaticRule(t *testing.T) {
	in := nodeInput()
	key := "manifests/" + relID + ".json"
	in.Release.Spec.Workload.NodeServer.RouteTimeoutSeconds = 120
	in.Release.Spec.Workload.NodeServer.StaticMounts = []v1alpha1.StaticMount{{PathPrefix: "/_next/static/", ManifestKey: key},
		{PathPrefix: "/favicon.ico", ManifestKey: key}, {PathPrefix: "/", ManifestKey: key}}
	d := workload.NodeServer{EdgeNamespace: "ployd-system", EdgeService: "ployd-edge", EdgePort: 80}
	objs, err := d.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	var route, grant *unstructured.Unstructured
	for _, o := range objs {
		if u, ok := o.(*unstructured.Unstructured); ok {
			switch u.GroupVersionKind() {
			case workload.HTTPRouteGVK:
				route = u
			case workload.ReferenceGrantGVK:
				grant = u
			}
		}
	}
	if route == nil || grant == nil || grant.GetNamespace() != "ployd-system" || grant.GetName() != workload.ReferenceGrantName(ns) {
		t.Fatalf("objects %v", objs)
	}
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	if len(rules) != 2 {
		t.Fatalf("rules %v", rules)
	}
	static := rules[0].(map[string]any)
	matches := static["matches"].([]any)
	if len(matches) != 2 {
		t.Fatalf("matches %v", matches)
	}
	m0 := matches[0].(map[string]any)["path"].(map[string]any)
	m1 := matches[1].(map[string]any)["path"].(map[string]any)
	if m0["type"] != "PathPrefix" || m0["value"] != "/_next/static" || m1["type"] != "Exact" || m1["value"] != "/favicon.ico" {
		t.Fatalf("matches %v", matches)
	}
	ref := static["backendRefs"].([]any)[0].(map[string]any)
	if ref["name"] != "ployd-edge" || ref["namespace"] != "ployd-system" || ref["port"] != int64(80) || static["timeouts"] != nil {
		t.Fatalf("static backend %v", static)
	}
	app := rules[1].(map[string]any)
	if app["matches"] != nil || app["timeouts"].(map[string]any)["request"] != "120s" {
		t.Fatalf("app rule %v", app)
	}
	// No edge configured: the pods serve everything.
	objs, _ = workload.NodeServer{}.Render(in)
	for _, o := range objs {
		if u, ok := o.(*unstructured.Unstructured); ok && u.GroupVersionKind() == workload.HTTPRouteGVK {
			if rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules"); len(rules) != 1 {
				t.Fatalf("rules without an edge: %v", rules)
			}
		}
		if u, ok := o.(*unstructured.Unstructured); ok && u.GroupVersionKind() == workload.ReferenceGrantGVK {
			t.Fatal("a ReferenceGrant without static mounts")
		}
	}
}

// WP-14: a node-server PREVIEW is routed through ployd-edge (its wake
// proxy, which also serves its static mounts and protects it), with the
// wake hold on top of the app's timeout and the grant that lets the team's
// route use the edge Service; production stays direct to the app Service.
func TestNodeServerPreviewRoutesThroughEdge(t *testing.T) {
	d := workload.NodeServer{EdgeNamespace: "ployd-system", EdgeService: "ployd-edge", EdgePort: 80}
	in := nodeInput()
	in.Environment.Spec.Kind = v1alpha1.EnvironmentPreview
	in.Scaling = workload.Scaling{Min: 1, Max: 1}
	in.Release.Spec.Workload.NodeServer.StaticMounts = []v1alpha1.StaticMount{{PathPrefix: "/_next/static/",
		ManifestKey: "manifests/x.json"}}
	backends := func(objs []client.Object) (refs []map[string]any, timeouts []any, grants int) {
		for _, o := range objs {
			u, ok := o.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			switch u.GroupVersionKind() {
			case workload.ReferenceGrantGVK:
				grants++
				if u.GetNamespace() != "ployd-system" {
					t.Fatalf("grant in %s", u.GetNamespace())
				}
			case workload.HTTPRouteGVK:
				rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
				for _, r := range rules {
					rule := r.(map[string]any)
					refs = append(refs, rule["backendRefs"].([]any)[0].(map[string]any))
					timeouts = append(timeouts, rule["timeouts"])
				}
			}
		}
		return refs, timeouts, grants
	}
	objs, err := d.Render(in)
	if err != nil {
		t.Fatal(err)
	}
	refs, timeouts, grants := backends(objs)
	if len(refs) != 1 || grants != 1 || refs[0]["name"] != "ployd-edge" || refs[0]["namespace"] != "ployd-system" ||
		refs[0]["port"] != int64(80) {
		t.Fatalf("preview route backends %v grants %d", refs, grants)
	}
	if timeouts[0].(map[string]any)["request"] != "90s" {
		t.Fatalf("preview route timeout %v", timeouts)
	}
	// The app's own timeout plus the wake hold.
	in.Release.Spec.Workload.NodeServer.RouteTimeoutSeconds = 120
	objs, _ = d.Render(in)
	if _, timeouts, _ := backends(objs); timeouts[0].(map[string]any)["request"] != "150s" {
		t.Fatalf("preview route timeout %v", timeouts)
	}
	// Asleep: still routed to the edge (which wakes it), zero pods.
	slept := d.Sleep(objs)
	if refs, _, _ := backends(slept); len(refs) != 1 || refs[0]["name"] != "ployd-edge" {
		t.Fatalf("sleeping preview route %v", refs)
	}
	for _, o := range slept {
		if dep, ok := o.(*appsv1.Deployment); ok && *dep.Spec.Replicas != 0 {
			t.Fatalf("asleep with %d replicas", *dep.Spec.Replicas)
		}
	}

	// Production: straight to the app Service (the edge only gets the
	// static mounts).
	in.Environment.Spec.Kind = v1alpha1.EnvironmentProduction
	objs, _ = d.Render(in)
	refs, _, _ = backends(objs)
	if len(refs) != 2 || refs[1]["name"] != in.Environment.Name || refs[1]["namespace"] != nil {
		t.Fatalf("production backends %v", refs)
	}
	// No edge configured: a preview goes straight to its Service too.
	in.Environment.Spec.Kind = v1alpha1.EnvironmentPreview
	objs, _ = workload.NodeServer{}.Render(in)
	if refs, _, grants := backends(objs); len(refs) != 1 || refs[0]["name"] != in.Environment.Name || grants != 0 {
		t.Fatalf("preview without an edge %v", refs)
	}
}

// A protected production server app goes through ployd-edge, which is the
// only place protection is enforced; an unprotected one stays direct.
func TestNodeServerProtectedProductionRoutesThroughEdge(t *testing.T) {
	d := workload.NodeServer{EdgeNamespace: "ployd-system", EdgeService: "ployd-edge", EdgePort: 80}
	in := nodeInput()
	in.Environment.Spec.Kind = v1alpha1.EnvironmentProduction
	backend := func() string {
		objs, err := d.Render(in)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			if u, ok := o.(*unstructured.Unstructured); ok && u.GroupVersionKind() == workload.HTTPRouteGVK {
				rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
				return rules[len(rules)-1].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)["name"].(string)
			}
		}
		t.Fatal("no route")
		return ""
	}
	if got := backend(); got == "ployd-edge" {
		t.Fatalf("unprotected production routed to %s", got)
	}
	in.Environment.Spec.Protected = true
	if got := backend(); got != "ployd-edge" {
		t.Fatalf("protected production routed to %s", got)
	}
}
