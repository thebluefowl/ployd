// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package manifests is the manifests and helm workload drivers (WP-29): the
// release's bundle (internal/bundle, rendered at build time) applied to the
// team namespace. Both types render identically, so helm is this driver
// under another type (workload/helm).
//
// Guardrails: the bundle is validated again here (team namespace only, the
// kind allowlist, no privileged pods), every object is stamped with the
// Ployd labels and ownership annotation (user values for those lose) and
// every pod template gets the environment's labels so logs, quotas and
// network policy see it. Readiness is every Deployment and StatefulSet of
// the bundle rolled out; a rollback is a new release with the old bundle.
package manifests

import (
	"errors"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/bundle"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

// ErrNoBundle means the release records no bundle, or the operator could
// not hand it over.
var ErrNoBundle = errors.New("workload: release has no bundle")

// Driver is the manifests driver; Workload selects the type it serves
// (manifests by default).
type Driver struct {
	Workload v1alpha1.WorkloadType
	// CrashLoopRestarts fails the rollout at once (default 3).
	CrashLoopRestarts int32
}

// Type implements workload.Driver.
func (d Driver) Type() v1alpha1.WorkloadType {
	if d.Workload == "" {
		return v1alpha1.WorkloadManifests
	}
	return d.Workload
}

// PruneKinds implements workload.Pruner.
func (Driver) PruneKinds() []client.Object {
	return []client.Object{&appsv1.Deployment{}, &appsv1.StatefulSet{}, &corev1.Service{}, &corev1.ConfigMap{},
		&corev1.ServiceAccount{}, &autoscalingv2.HorizontalPodAutoscaler{}, &policyv1.PodDisruptionBudget{},
		&batchv1.Job{}, &batchv1.CronJob{}}
}

// Kinds implements workload.Driver.
func (d Driver) Kinds() []client.Object {
	return append(d.PruneKinds(), workload.Unstructured(workload.HTTPRouteGVK, "", ""))
}

func (d Driver) spec(in workload.Input) (*v1alpha1.BundleWorkload, error) {
	if in.Release == nil || in.Release.Spec.Workload.Type != d.Type() {
		return nil, fmt.Errorf("workload: not a %s release", d.Type())
	}
	w := in.Release.Spec.Workload
	if d.Type() == v1alpha1.WorkloadHelm {
		return w.Helm, nil
	}
	return w.Manifests, nil
}

// Endpoints implements workload.Driver: the exposed Service, if any.
func (d Driver) Endpoints(in workload.Input) []workload.Endpoint {
	spec, _ := d.spec(in)
	if spec == nil || spec.Expose == nil {
		return nil
	}
	return []workload.Endpoint{{Namespace: in.Environment.Namespace, Name: spec.Expose.Service, Port: spec.Expose.Port}}
}

// Render implements workload.Driver.
func (d Driver) Render(in workload.Input) ([]client.Object, error) {
	spec, err := d.spec(in)
	if err != nil {
		return nil, err
	}
	if spec == nil || len(in.Bundle) == 0 {
		return nil, ErrNoBundle
	}
	if got := bundle.Digest(in.Bundle); got != spec.Digest {
		return nil, fmt.Errorf("workload: bundle digest %s is not the release's %s", got, spec.Digest)
	}
	objs, err := bundle.Decode(in.Bundle)
	if err != nil {
		return nil, err
	}
	env := in.Environment
	if err := bundle.Validate(objs, env.Namespace); err != nil {
		return nil, err
	}
	if env.Spec.Kind != v1alpha1.EnvironmentProduction {
		// Objects keep the names the repo gave them, so two environments
		// would fight over them.
		return nil, errors.New("workload: manifests and helm releases deploy to production only")
	}
	routed := spec.Expose != nil && in.Route != nil && len(in.Route.Hostnames) > 0
	if routed {
		if env.Spec.Protected {
			return nil, errors.New("workload: a protected environment cannot route to a manifests or helm release")
		}
		if !hasPort(objs, spec.Expose) {
			return nil, fmt.Errorf("workload: Service %q has no port %d in the bundle", spec.Expose.Service, spec.Expose.Port)
		}
	}
	out := make([]client.Object, 0, len(objs)+1)
	for _, o := range objs {
		stamp(o, in, spec.Digest)
		out = append(out, o)
	}
	if routed {
		out = append(out, workload.HTTPRoute(in, in.Route,
			workload.Backend{Name: spec.Expose.Service, Port: int64(spec.Expose.Port)}, 0))
	}
	return out, nil
}

func hasPort(objs []*unstructured.Unstructured, e *v1alpha1.BundleExpose) bool {
	for _, o := range objs {
		if o.GetKind() != "Service" || o.GetName() != e.Service {
			continue
		}
		ports, _, _ := unstructured.NestedSlice(o.Object, "spec", "ports")
		for _, p := range ports {
			if m, _ := p.(map[string]any); m != nil && m["port"] == int64(e.Port) {
				return true
			}
		}
	}
	return false
}

// stamp makes o the Environment's: its namespace, the Ployd labels and
// ownership annotation over whatever the repo set, and the labels (and, for
// Deployments and StatefulSets, the release and env hash) of its pods. A
// Job's pod template is immutable, so it gets only what never changes.
func stamp(o *unstructured.Unstructured, in workload.Input, digest string) {
	rel := in.Release.Spec.ID
	o.SetNamespace(in.Environment.Namespace)
	l := o.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	for k, v := range workload.Labels(in, rel) {
		l[k] = v
	}
	l[v1alpha1.LabelBundle] = "true"
	o.SetLabels(l)
	a := o.GetAnnotations()
	if a == nil {
		a = map[string]string{}
	}
	a[v1alpha1.AnnotationBundleDigest] = digest
	o.SetAnnotations(a)

	path := podTemplatePath(o)
	if path == nil {
		return
	}
	tpl, _, _ := unstructured.NestedMap(o.Object, path...)
	if tpl == nil {
		tpl = map[string]any{}
	}
	release := ""
	if o.GetKind() != "Job" {
		release = rel
	}
	meta, _ := tpl["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	labels, _ := meta["labels"].(map[string]any)
	if labels == nil {
		labels = map[string]any{}
	}
	for k, v := range workload.Labels(in, release) {
		labels[k] = v
	}
	meta["labels"] = labels
	if in.EnvHash != "" && release != "" {
		ann, _ := meta["annotations"].(map[string]any)
		if ann == nil {
			ann = map[string]any{}
		}
		ann[workload.AnnotationEnvHash] = in.EnvHash
		meta["annotations"] = ann
	}
	tpl["metadata"] = meta
	if spec, _ := tpl["spec"].(map[string]any); spec != nil && in.EnvSecret != "" {
		cs, _ := spec["containers"].([]any)
		for _, c := range cs {
			if m, _ := c.(map[string]any); m != nil {
				from, _ := m["envFrom"].([]any)
				m["envFrom"] = append(slices.Clone(from), map[string]any{"secretRef": map[string]any{"name": in.EnvSecret}})
			}
		}
	}
	_ = unstructured.SetNestedMap(o.Object, tpl, path...)
}

func podTemplatePath(o *unstructured.Unstructured) []string {
	switch o.GetKind() {
	case "Deployment", "StatefulSet", "Job":
		return []string{"spec", "template"}
	case "CronJob":
		return []string{"spec", "jobTemplate", "spec", "template"}
	}
	return nil
}

// Ready implements workload.Driver: every Deployment and StatefulSet of the
// bundle runs this release, fully rolled out.
func (d Driver) Ready(in workload.Input, live workload.Live) workload.Readiness {
	if in.Release == nil {
		return workload.Readiness{Message: "no release"}
	}
	rel := in.Release.Spec.ID
	restarts := d.CrashLoopRestarts
	if restarts <= 0 {
		restarts = 3
	}
	var rolled, total, readyPods int32
	var waiting string
	for _, o := range live.Objects {
		u, _ := o.(*unstructured.Unstructured)
		if u == nil || u.GetKind() != "Deployment" && u.GetKind() != "StatefulSet" {
			continue
		}
		total++
		r := rollout(u, rel)
		readyPods += r.ready
		switch {
		case r.failed != "":
			return workload.Readiness{Failed: true, Reason: "readiness_timeout", Message: u.GetKind() + " " + u.GetName() + ": " + r.failed,
				ReadyReplicas: readyPods}
		case r.done:
			rolled++
		case waiting == "":
			waiting = fmt.Sprintf("%s %s: %s", u.GetKind(), u.GetName(), r.waiting)
		}
	}
	for _, o := range live.Pods {
		p, ok := o.(*corev1.Pod)
		if !ok || p.Labels[v1alpha1.LabelRelease] != rel || p.DeletionTimestamp != nil {
			continue
		}
		for _, cs := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
			if w := cs.State.Waiting; w != nil && w.Reason == "CrashLoopBackOff" && cs.RestartCount >= restarts {
				return workload.Readiness{Failed: true, Reason: "crash_loop", ReadyReplicas: readyPods,
					Message: fmt.Sprintf("pod %s is crash-looping (%d restarts)", p.Name, cs.RestartCount)}
			}
		}
	}
	if rolled < total {
		return workload.Readiness{Message: waiting, ReadyReplicas: readyPods}
	}
	return workload.Readiness{Ready: true, ReadyReplicas: readyPods, Message: fmt.Sprintf("%d workloads rolled out", total)}
}

type rolloutState struct {
	done            bool
	ready           int32
	waiting, failed string
}

// status is what a rollout is judged on, the same for Deployments and
// StatefulSets.
type status struct {
	release                         string
	want                            int32
	generation, observed            int64
	replicas, updated, ready, avail int32
	deadline                        string
}

func rollout(u *unstructured.Unstructured, rel string) rolloutState {
	s := status{want: 1}
	if u.GetKind() == "Deployment" {
		var d appsv1.Deployment
		if runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &d) != nil {
			return rolloutState{waiting: "unreadable"}
		}
		if d.Spec.Replicas != nil {
			s.want = *d.Spec.Replicas
		}
		s.release, s.generation, s.observed = d.Spec.Template.Labels[v1alpha1.LabelRelease], d.Generation, d.Status.ObservedGeneration
		s.replicas, s.updated, s.ready, s.avail = d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas
		for _, c := range d.Status.Conditions {
			if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
				s.deadline = c.Message
			}
		}
	} else {
		var d appsv1.StatefulSet
		if runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &d) != nil {
			return rolloutState{waiting: "unreadable"}
		}
		if d.Spec.Replicas != nil {
			s.want = *d.Spec.Replicas
		}
		s.release, s.generation, s.observed = d.Spec.Template.Labels[v1alpha1.LabelRelease], d.Generation, d.Status.ObservedGeneration
		s.replicas, s.updated, s.ready, s.avail = d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas
		s.avail = s.ready // a StatefulSet pod counts once ready
	}
	switch {
	case s.release != rel:
		return rolloutState{waiting: "does not run release " + rel + " yet"}
	case s.observed < s.generation:
		return rolloutState{waiting: "rollout not observed yet"}
	case s.deadline != "":
		return rolloutState{failed: s.deadline, ready: s.ready}
	case s.updated >= s.want && s.replicas == s.updated && s.avail >= s.want:
		return rolloutState{done: true, ready: s.ready}
	}
	return rolloutState{ready: s.ready, waiting: fmt.Sprintf("rolling out: %d/%d pods ready", s.ready, s.want)}
}
