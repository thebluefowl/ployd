// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

// WP-13: node-server environments against a real API server. envtest runs
// no controller-manager or kubelet, so the tests play their part: they
// write Deployment status and create pods with the statuses a kubelet
// would report.
package operator_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/edgeserver"
	"github.com/thebluefowl/ployd/internal/operator"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

func image(n byte) string {
	return "ployd-registry.ployd-system:5000/acme/web@sha256:" + strings.Repeat(hex.EncodeToString([]byte{n}), 32)
}

// seedServerRelease is what ployd-build writes for a node-server build:
// the release (image_ref, port, health_path) and the pointer swap.
func seedServerRelease(t *testing.T, s seeded, envID, img string, cfg map[string]any) db.Release {
	t.Helper()
	ctx := context.Background()
	var rel db.Release
	sha := strings.Repeat(hex.EncodeToString([]byte{byte(time.Now().UnixNano())}), 20)
	err := store.WithTx(ctx, func(r *db.Repos) error {
		b, err := r.Builds.Create(ctx, db.Build{ProjectID: s.prj.ID, CommitSHA: sha, Branch: "main", Trigger: "push"})
		if err != nil {
			return err
		}
		if _, err := r.Builds.Finish(ctx, b.ID, db.BuildResult{Status: "succeeded", FinishedAt: time.Now()}); err != nil {
			return err
		}
		rel, err = r.Releases.Create(ctx, db.Release{EnvironmentID: envID, BuildID: &b.ID, Source: "deploy",
			Workload: "node-server", ResolvedConfig: cfg})
		if err != nil {
			return err
		}
		return r.Environments.SetCurrentRelease(ctx, envID, rel.ID)
	})
	if err != nil {
		t.Fatal(err)
	}
	// image_ref, port and health_path have no repo method here (ployd-build,
	// WP-13 part a, writes them in its transaction); the outbox rows come
	// after them so the operator never sees a release without its image.
	if _, err := store.Pool.Exec(ctx, `UPDATE releases SET image_ref = $2, port = 8080, health_path = '/healthz' WHERE id = $1`,
		rel.ID, img); err != nil {
		t.Fatal(err)
	}
	for kind, id := range map[string]string{"release": rel.ID, "environment": envID} {
		if _, err := store.Outbox.Enqueue(ctx, kind, id); err != nil {
			t.Fatal(err)
		}
	}
	return rel
}

func getDeployment(ns, name string) (*appsv1.Deployment, error) {
	var d appsv1.Deployment
	err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, &d)
	return &d, err
}

// rolledOut plays the Deployment controller: every replica updated and
// available.
func rolledOut(t *testing.T, d *appsv1.Deployment) {
	t.Helper()
	n := int32(1)
	if d.Spec.Replicas != nil {
		n = *d.Spec.Replicas
	}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n,
		ReadyReplicas: n, AvailableReplicas: n}
	if err := k8sClient.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

func envState(t *testing.T, id string) (state string, deployed, failed *string) {
	t.Helper()
	if err := store.Pool.QueryRow(context.Background(), `SELECT state, deployed_release_id, failed_release_id
		FROM environments WHERE id = $1`, id).Scan(&state, &deployed, &failed); err != nil {
		t.Fatal(err)
	}
	return
}

// A node-server release renders a Deployment (image by digest, readiness on
// the health path, runtime env from a per-Environment Secret, 90 s grace for
// Next.js), a Service, an HTTPRoute straight to it and an HPA (production:
// min 2 from config, max from the team's settings); the team namespace gets
// its NetworkPolicies. Once the pods are ready the environment serves it.
func TestNodeServerDeploys(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "srv-ok")
	if _, err := store.Pool.Exec(ctx, `UPDATE teams SET quota = '{"maxReplicas": 3}' WHERE id = $1`, s.team.ID); err != nil {
		t.Fatal(err)
	}
	for _, v := range []db.EnvVar{
		{Key: "DATABASE_URL", Kind: "runtime", Scope: "production", Value: "postgres://db/app"},
		{Key: "PUBLIC_NAME", Kind: "runtime_public", Scope: "production", Value: "web"},
		{Key: "NPM_TOKEN", Kind: "build", Scope: "production", Value: "build-only"},
		{Key: "DATABASE_URL", Kind: "runtime", Scope: "preview", Value: "postgres://db/preview"},
	} {
		v.ProjectID = s.prj.ID
		if _, err := store.EnvVars.Create(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	rel := seedServerRelease(t, s, s.env.ID, image(1), map[string]any{"build": map[string]any{"framework": "nextjs"}})
	name := operator.CRName(s.env.ID)

	var dep *appsv1.Deployment
	eventually(t, "Deployment", func() error {
		var err error
		if dep, err = getDeployment(s.ns(), name); err != nil {
			return err
		}
		if dep.Spec.Template.Labels[v1alpha1.LabelRelease] != rel.ID {
			return fmt.Errorf("template release %q", dep.Spec.Template.Labels[v1alpha1.LabelRelease])
		}
		// The rest of the objects are applied in the same reconcile, the
		// HPA last.
		var hpa autoscalingv2.HorizontalPodAutoscaler
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name}, &hpa)
	})
	pod := dep.Spec.Template.Spec
	admitted(t, s.ns(), "the app Deployment's pod", pod) // WP-18: restricted
	c := pod.Containers[0]
	switch {
	case c.Image != image(1):
		t.Fatal("image", c.Image)
	case c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != "/healthz":
		t.Fatal("readiness", c.ReadinessProbe)
	case *pod.TerminationGracePeriodSeconds != operator.GraceNextJS:
		t.Fatal("grace", *pod.TerminationGracePeriodSeconds)
	case len(c.EnvFrom) != 1 || c.EnvFrom[0].SecretRef.Name != name+operator.EnvSecretSuffix:
		t.Fatal("envFrom", c.EnvFrom)
	case dep.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue() != 0:
		t.Fatal("strategy", dep.Spec.Strategy)
	case len(dep.OwnerReferences) != 1 || dep.OwnerReferences[0].Kind != "Environment":
		t.Fatal("owner", dep.OwnerReferences)
	}
	var sec corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name + operator.EnvSecretSuffix}, &sec); err != nil {
		t.Fatal(err)
	}
	if len(sec.Data) != 2 || string(sec.Data["DATABASE_URL"]) != "postgres://db/app" || string(sec.Data["PUBLIC_NAME"]) != "web" {
		t.Fatalf("runtime env (decrypted, production, no build vars): %v", sec.Data)
	}
	if sec.Annotations[workload.AnnotationEnvHash] != dep.Spec.Template.Annotations[workload.AnnotationEnvHash] {
		t.Fatal("pods carry the Secret's hash")
	}
	var svc corev1.Service
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name}, &svc); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Ports[0].Port != 80 || svc.Spec.Ports[0].TargetPort.IntValue() != 8080 ||
		svc.Spec.Selector[v1alpha1.LabelEnvironment] != s.env.ID {
		t.Fatal("service", svc.Spec)
	}
	var hpa autoscalingv2.HorizontalPodAutoscaler
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name}, &hpa); err != nil {
		t.Fatal(err)
	}
	if *hpa.Spec.MinReplicas != 2 || hpa.Spec.MaxReplicas != 3 || hpa.Spec.ScaleTargetRef.Name != name {
		t.Fatal("hpa", hpa.Spec)
	}
	route, err := getU(operator.HTTPRouteGVK, s.ns(), name)
	if err != nil {
		t.Fatal(err)
	}
	hosts, _, _ := unstructured.NestedStringSlice(route.Object, "spec", "hostnames")
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	backend := rules[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)
	if !slices.Equal(hosts, []string{"srv-ok." + mainDomain}) || backend["name"] != name || backend["namespace"] != nil {
		t.Fatalf("route straight to the app Service: %v %v", hosts, backend)
	}
	var pols networkingv1.NetworkPolicyList
	if err := k8sClient.List(ctx, &pols, client.InNamespace(s.ns())); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range pols.Items {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{workload.PolicyAllow, workload.PolicyDefaultDeny}) {
		t.Fatal("network policies", names)
	}

	// Not ready yet: nothing is recorded.
	if env, _ := getEnv(s); env.Status.CurrentRelease != "" {
		t.Fatal("serving before the pods are ready")
	}
	// HPA leaves replicas to itself; the Deployment controller would set 1.
	rolledOut(t, dep)
	eventually(t, "serving", func() error {
		env, err := getEnv(s)
		if err != nil {
			return err
		}
		if env.Status.CurrentRelease != operator.CRName(rel.ID) || env.Status.Phase != v1alpha1.PhaseRunning ||
			!meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionReady) {
			return fmt.Errorf("status %+v", env.Status)
		}
		return nil
	})
	evs := deployEvents(t, s.env.ID)
	if len(evs) != 1 || evs[0].Data["releaseId"] != rel.ID {
		t.Fatalf("deploy.succeeded: %+v", evs)
	}
	validateEvent(t, evs[0])

	// Changing a variable does not restart pods; the next deploy picks it up.
	vars, _ := store.EnvVars.ListByProject(ctx, s.prj.ID)
	for _, v := range vars {
		if v.Key == "DATABASE_URL" && v.Scope == "production" {
			if _, err := store.EnvVars.Update(ctx, v.ID, "postgres://db/v2", "runtime", nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := store.Outbox.Enqueue(ctx, "environment", s.env.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	_ = k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name + operator.EnvSecretSuffix}, &sec)
	if string(sec.Data["DATABASE_URL"]) != "postgres://db/app" {
		t.Fatal("the Secret changed without a deploy")
	}
	rel2 := seedServerRelease(t, s, s.env.ID, image(2), nil)
	eventually(t, "new env on the next deploy", func() error {
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name + operator.EnvSecretSuffix}, &sec); err != nil {
			return err
		}
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		if string(sec.Data["DATABASE_URL"]) != "postgres://db/v2" || d.Spec.Template.Labels[v1alpha1.LabelRelease] != rel2.ID ||
			d.Spec.Template.Annotations[workload.AnnotationEnvHash] != sec.Annotations[workload.AnnotationEnvHash] {
			return fmt.Errorf("secret %s, template %v", sec.Data["DATABASE_URL"], d.Spec.Template.Annotations)
		}
		if *d.Spec.Template.Spec.TerminationGracePeriodSeconds != operator.GraceDefault {
			return fmt.Errorf("grace %d", *d.Spec.Template.Spec.TerminationGracePeriodSeconds)
		}
		return nil
	})
}

// A rollout whose new pods crash-loop is halted: the Deployment keeps its
// old pods (maxUnavailable 0, nothing scaled down by the operator), the
// environment still reports the old release as current, its phase and
// Postgres state are failed, and deploy.failed is written once.
func TestFailedRolloutKeepsOldRelease(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "srv-fail")
	name := operator.CRName(s.env.ID)
	rel1 := seedServerRelease(t, s, s.env.ID, image(3), nil)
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

	rel2 := seedServerRelease(t, s, s.env.ID, image(4), nil)
	var dep *appsv1.Deployment
	eventually(t, "second rollout starts", func() error {
		var err error
		if dep, err = getDeployment(s.ns(), name); err != nil {
			return err
		}
		if dep.Spec.Template.Labels[v1alpha1.LabelRelease] != rel2.ID {
			return fmt.Errorf("template %v", dep.Spec.Template.Labels)
		}
		return nil
	})
	// The Deployment controller's view: one new pod surged, old ones serving.
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 3, UpdatedReplicas: 1,
		ReadyReplicas: 2, AvailableReplicas: 2}
	if err := k8sClient.Status().Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
	// The kubelet's view of the new pod: it exits at start. (The team
	// namespace enforces PodSecurity "restricted" and a quota, WP-18.)
	quotaReady(t, s.ns())
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: s.ns(), Name: name + "-new",
		Labels: map[string]string{v1alpha1.LabelEnvironment: s.env.ID, v1alpha1.LabelRelease: rel2.ID}},
		Spec: corev1.PodSpec{SecurityContext: workload.RestrictedPod(),
			Containers: []corev1.Container{{Name: "app", Image: image(4), SecurityContext: workload.RestrictedContainer()}}}}
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", Image: image(4), RestartCount: 4,
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: "Error: boom"}}}}
	if err := k8sClient.Status().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	eventually(t, "rollout failed", func() error {
		env, err := getEnv(s)
		if err != nil {
			return err
		}
		c := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionReady)
		if env.Status.Phase != v1alpha1.PhaseFailed || c == nil || c.Reason != "RolloutFailed" {
			return fmt.Errorf("status %+v", env.Status)
		}
		if env.Status.CurrentRelease != operator.CRName(rel1.ID) {
			return fmt.Errorf("current release moved to %s", env.Status.CurrentRelease)
		}
		return nil
	})
	state, deployed, failed := envState(t, s.env.ID)
	if state != "failed" || *deployed != rel1.ID || failed == nil || *failed != rel2.ID {
		t.Fatalf("state %s deployed %v failed %v", state, deployed, failed)
	}
	// Reconciling again writes no second event.
	if _, err := store.Outbox.Enqueue(ctx, "environment", s.env.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	evs := deployEventsOf(t, s.env.ID, "deploy.failed")
	if len(evs) != 1 || evs[0].Data["reason"] != "crash_loop" || evs[0].Data["releaseId"] != rel2.ID ||
		!strings.Contains(fmt.Sprint(evs[0].Data["message"]), "boom") {
		t.Fatalf("deploy.failed: %+v", evs)
	}
	validateEvent(t, evs[0])
	// The operator never scaled the old pods away: the Deployment is still
	// a rolling update holding them (the rollout is halted, not undone).
	if d, _ := getDeployment(s.ns(), name); d.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue() != 0 {
		t.Fatal("strategy changed")
	}
}

// A sleeping preview has no pods and no HPA; Wake (ployd-api's side of the
// edge stream) flips it in Postgres, the operator scales it to one pod and,
// once ready, marks it running and writes preview.woken.
func TestPreviewSleepsAndWakes(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "srv-prev")
	branch := "feat"
	prev, err := store.Environments.Create(ctx, db.Environment{ProjectID: s.prj.ID, Kind: "preview", RefBranch: &branch,
		Hostname: "srv-prev-feat." + mainDomain})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pool.Exec(ctx, `UPDATE environments SET asleep = true WHERE id = $1`, prev.ID); err != nil {
		t.Fatal(err)
	}
	rel := seedServerRelease(t, s, prev.ID, image(5), nil)
	ps := s
	ps.env = prev
	name := operator.CRName(prev.ID)
	eventually(t, "asleep", func() error {
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 0 || d.Spec.Template.Labels[v1alpha1.LabelRelease] != rel.ID {
			return fmt.Errorf("replicas %v", d.Spec.Replicas)
		}
		if d.Status.ObservedGeneration != d.Generation {
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation}
			if err := k8sClient.Status().Update(ctx, d); err != nil {
				return err
			}
		}
		env, err := getEnv(ps)
		if err != nil {
			return err
		}
		if env.Status.Phase != v1alpha1.PhaseSleeping {
			return fmt.Errorf("phase %s", env.Status.Phase)
		}
		return nil
	})
	var hpa autoscalingv2.HorizontalPodAutoscaler
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: name}, &hpa); err == nil {
		t.Fatal("a preview has no HPA")
	}
	if state, _, _ := envState(t, prev.ID); state != "sleeping" {
		t.Fatal("state", state)
	}

	res, err := edgeserver.Wake(ctx, store, prev.ID)
	if err != nil || res.GetOutcome().String() != "WAKE_OUTCOME_WAKING" {
		t.Fatalf("wake: %v %v", res, err)
	}
	eventually(t, "awake", func() error {
		d, err := getDeployment(s.ns(), name)
		if err != nil {
			return err
		}
		if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 {
			return fmt.Errorf("replicas %v", d.Spec.Replicas)
		}
		if d.Status.ObservedGeneration != d.Generation || d.Status.AvailableReplicas != 1 {
			rolledOut(t, d)
		}
		env, err := getEnv(ps)
		if err != nil {
			return err
		}
		if env.Status.Phase != v1alpha1.PhaseRunning {
			return fmt.Errorf("phase %s", env.Status.Phase)
		}
		if state, _, _ := envState(t, prev.ID); state != "running" {
			return fmt.Errorf("state %s", state)
		}
		return nil
	})
	evs := deployEventsOf(t, prev.ID, "preview.woken")
	if len(evs) != 1 {
		t.Fatalf("preview.woken: %+v", evs)
	}
	validateEvent(t, evs[0])
}

// deployEventsOf lists an environment's events of one type.
func deployEventsOf(t *testing.T, envID, typ string) []db.Event {
	t.Helper()
	rows, err := store.Pool.Query(context.Background(), `SELECT seq, id, type, occurred_at, team_id, project_id,
		environment_id, actor, trigger, data FROM events WHERE environment_id = $1 AND type = $2 ORDER BY seq`, envID, typ)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Event])
	if err != nil {
		t.Fatal(err)
	}
	return evs
}
