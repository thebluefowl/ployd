// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"errors"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// NodeServer is the node-server driver (WP-13): a Node.js server image run
// as a Deployment behind a Service, with an HTTPRoute from the shared
// Gateway straight to that Service and, in production, a CPU HPA.
//
// Rollouts are rolling updates that never take an old pod down before a
// new one is ready (maxUnavailable 0), so a release whose pods never pass
// readiness leaves the old pods serving; Ready reports it Failed once the
// Deployment's progress deadline passes or a new pod is crash-looping.
// Previews sleep at zero pods (Sleep) and wake to one (Wake).
type NodeServer struct {
	// DefaultGraceSeconds is terminationGracePeriodSeconds when the release
	// sets none (the operator resolves 90 s for Next.js before this).
	DefaultGraceSeconds int64
	// CPURequest per pod (the HPA's 100 %), default 100m.
	CPURequest string
	// CrashLoopRestarts is how many restarts of a new pod in CrashLoopBackOff
	// fail the rollout at once, before the progress deadline (default 3).
	CrashLoopRestarts int32
	// EdgeNamespace, EdgeService and EdgePort name the ployd-edge Service
	// that serves a release's static mounts (WP-15, static.go); empty
	// sends everything to the pods.
	EdgeNamespace string
	EdgeService   string
	EdgePort      int64
	// SQLite runs apps whose project has a SQLite database (sqlite.go).
	SQLite SQLiteConfig
}

// Annotations and names the driver writes.
const (
	// AnnotationEnvHash on the pod template: the env Secret's content hash
	// the pods were started with.
	AnnotationEnvHash = "ployd.dev/env-hash"
	// AnnotationExternalEnvHash on the pod template: the hash of the Secret
	// External Secrets Operator wrote; a rotated value changes it (WP-28).
	AnnotationExternalEnvHash = "ployd.dev/external-env-hash"
	// ContainerName is the app container.
	ContainerName = "app"
	// ServicePort is the port of the app Service (HTTP).
	ServicePort = 80
	// DefaultPort is the app's port when the release sets none.
	DefaultPort = 3000
	// DefaultRouteTimeoutSeconds is ployd-edge's upstream timeout when the
	// release sets none ([server] route_timeout).
	DefaultRouteTimeoutSeconds = 60
	// WakeHoldSeconds is how long ployd-edge holds a request for a sleeping
	// preview (EdgeSettings.wake_timeout_seconds, default 30).
	WakeHoldSeconds = 30
	// preStopSeconds keeps a terminating pod serving while the Gateway
	// drops it from its endpoints (the drain's minimum, drain.go).
	preStopSeconds = 5
)

// Type implements Driver.
func (NodeServer) Type() v1alpha1.WorkloadType { return v1alpha1.WorkloadNodeServer }

// Kinds implements Driver.
func (NodeServer) Kinds() []client.Object {
	return []client.Object{&appsv1.Deployment{}, &appsv1.StatefulSet{}, &corev1.Service{},
		&corev1.ServiceAccount{}, &rbacv1.RoleBinding{}, &corev1.Secret{}, &networkingv1.NetworkPolicy{}, &autoscalingv2.HorizontalPodAutoscaler{},
		Unstructured(HTTPRouteGVK, "", "")}
}

// ErrNoImage means the release records no image.
var ErrNoImage = errors.New("workload: node-server release has no image")

func (d NodeServer) spec(in Input) (*v1alpha1.NodeServerWorkload, error) {
	if in.Release == nil || in.Release.Spec.Workload.NodeServer == nil || in.Release.Spec.Workload.NodeServer.Image == "" {
		return nil, ErrNoImage
	}
	return in.Release.Spec.Workload.NodeServer, nil
}

// Render implements Driver: Deployment, Service, the HTTPRoute when the
// environment has one and the HPA when scaling asks for it.
func (d NodeServer) Render(in Input) ([]client.Object, error) {
	ns, err := d.spec(in)
	if err != nil {
		return nil, err
	}
	env := in.Environment
	port := ns.Port
	if port == 0 {
		port = DefaultPort
	}
	hpa := in.Scaling.HPA && !in.Features.SQLite
	var objs []client.Object
	if in.Features.SQLite {
		if objs, err = d.sqlite(in, ns, port); err != nil {
			return nil, err
		}
	} else {
		objs = []client.Object{d.deployment(in, ns, port, hpa)}
	}
	objs = append(objs, d.service(in, port))
	edge := d.viaEdge(in)
	if in.Route != nil && len(in.Route.Hostnames) > 0 {
		if edge {
			// WP-14: a preview's every request goes to ployd-edge, which
			// protects it, serves its static mounts, wakes it when it
			// sleeps and forwards to the Service above. The route waits for
			// a wake (up to WakeHoldSeconds) on top of the app's timeout.
			timeout := ns.RouteTimeoutSeconds
			if timeout <= 0 {
				timeout = DefaultRouteTimeoutSeconds
			}
			objs = append(objs,
				ReferenceGrant(d.EdgeNamespace, d.EdgeService, env.Namespace, in.TeamID),
				HTTPRoute(in, in.Route, Backend{Namespace: d.EdgeNamespace, Name: d.EdgeService, Port: d.EdgePort},
					timeout+WakeHoldSeconds))
		} else {
			// Production goes straight to the app's Service.
			objs = append(objs, HTTPRoute(in, in.Route, Backend{Name: env.Name, Port: ServicePort}, ns.RouteTimeoutSeconds))
		}
	}
	if hpa {
		objs = append(objs, d.hpa(in))
	}
	if !edge {
		objs = d.withStatic(in, ns, objs)
	}
	return WithSidecars(in, objs)
}

// viaEdge: the environment's route goes through ployd-edge (a preview, or a
// protected environment, when an edge Service is configured): only the edge
// enforces protection.
func (d NodeServer) viaEdge(in Input) bool {
	return d.EdgeService != "" && (in.Environment.Spec.Kind == v1alpha1.EnvironmentPreview || in.Environment.Spec.Protected)
}

func (d NodeServer) deployment(in Input, ns *v1alpha1.NodeServerWorkload, port int32, hpa bool) *appsv1.Deployment {
	env := in.Environment
	timeout := in.RolloutTimeoutSeconds
	if timeout <= 0 {
		timeout = 300
	}
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name, Labels: Labels(in, "")},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: Selector(in)},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxUnavailable: ptr(intstr.FromInt32(0)), MaxSurge: ptr(intstr.FromInt32(1))}},
			ProgressDeadlineSeconds: ptr(timeout),
			RevisionHistoryLimit:    ptr(int32(3)),
			Template:                d.podTemplate(in, ns, port),
		},
	}
	if !hpa {
		// With an HPA the replica count is the HPA's: leaving it out keeps
		// server-side apply from fighting it.
		n := in.Scaling.Min
		if n <= 0 {
			n = 1
		}
		dep.Spec.Replicas = ptr(n)
	}
	return dep
}

// podTemplate is the app's pod (a Deployment's, or a SQLite app's
// StatefulSet's before sqlite.go adds its volume and sidecar).
func (d NodeServer) podTemplate(in Input, ns *v1alpha1.NodeServerWorkload, port int32) corev1.PodTemplateSpec {
	grace := d.DefaultGraceSeconds
	if grace <= 0 {
		grace = 30
	}
	if ns.TerminationGracePeriodSeconds != nil {
		grace = *ns.TerminationGracePeriodSeconds
	}
	probe := &corev1.Probe{PeriodSeconds: 2, FailureThreshold: 3, TimeoutSeconds: 2}
	if ns.HealthPath != "" {
		probe.HTTPGet = &corev1.HTTPGetAction{Path: ns.HealthPath, Port: intstr.FromString("http")}
	} else {
		probe.TCPSocket = &corev1.TCPSocketAction{Port: intstr.FromString("http")}
	}
	mem := in.MemoryMiB
	if mem <= 0 {
		mem = 512
	}
	cpu := d.CPURequest
	if cpu == "" {
		cpu = "100m"
	}
	c := corev1.Container{
		Name:    ContainerName,
		Image:   ns.Image,
		Command: ns.Command,
		Ports:   []corev1.ContainerPort{{Name: "http", ContainerPort: port, Protocol: corev1.ProtocolTCP}},
		Env:     []corev1.EnvVar{{Name: "PORT", Value: fmt.Sprint(port)}, HomeEnv},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu),
				corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
			Limits: corev1.ResourceList{corev1.ResourceMemory: *resource.NewQuantity(int64(mem)<<20, resource.BinarySI)},
		},
		ReadinessProbe: probe,
		// Drain (drain.go): keep serving while the Gateway drops the pod,
		// then wait for pending waitUntil work before SIGTERM.
		Lifecycle:                &corev1.Lifecycle{PreStop: preStopDrain(grace)},
		SecurityContext:          RestrictedContainer(),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
	if in.EnvSecret != "" {
		c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: in.EnvSecret}}}}
	}
	podAnn := map[string]string{}
	if in.EnvHash != "" {
		podAnn[AnnotationEnvHash] = in.EnvHash
	}
	if in.ExternalSecret != "" {
		// After the env Secret: an external variable wins over a plain one.
		c.EnvFrom = append(c.EnvFrom, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: in.ExternalSecret}}})
		podAnn[AnnotationExternalEnvHash] = in.ExternalHash
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: Labels(in, in.Release.Spec.ID), Annotations: podAnn},
		Spec: corev1.PodSpec{
			Containers:                    []corev1.Container{c},
			TerminationGracePeriodSeconds: ptr(grace),
			SecurityContext:               RestrictedPod(),
			AutomountServiceAccountToken:  ptr(false),
			EnableServiceLinks:            ptr(false),
		},
	}
}

func (d NodeServer) service(in Input, port int32) *corev1.Service {
	env := in.Environment
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name, Labels: Labels(in, "")},
		Spec: corev1.ServiceSpec{
			Selector: Selector(in),
			Ports: []corev1.ServicePort{{Name: "http", Port: ServicePort, TargetPort: intstr.FromInt32(port),
				Protocol: corev1.ProtocolTCP}},
		},
	}
}

func (d NodeServer) hpa(in Input) *autoscalingv2.HorizontalPodAutoscaler {
	env := in.Environment
	lo, hi := in.Scaling.Min, in.Scaling.Max
	if lo <= 0 {
		lo = 1
	}
	if hi < lo {
		hi = lo
	}
	target := in.Scaling.TargetCPUPercent
	if target <= 0 {
		target = 70
	}
	return &autoscalingv2.HorizontalPodAutoscaler{
		TypeMeta:   metav1.TypeMeta{APIVersion: "autoscaling/v2", Kind: "HorizontalPodAutoscaler"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name, Labels: Labels(in, "")},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: env.Name},
			MinReplicas:    ptr(lo),
			MaxReplicas:    hi,
			Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType,
				Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU,
					Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptr(target)}}}},
		},
	}
}

// Selector selects the environment's pods (every release: a rolling update
// moves traffic from old pods to new ones behind one Service).
func Selector(in Input) map[string]string {
	return map[string]string{v1alpha1.LabelEnvironment: in.Environment.Spec.ID}
}

// Sleep implements Sleeper: no pods and no HPA.
func (NodeServer) Sleep(objs []client.Object) []client.Object {
	out := make([]client.Object, 0, len(objs))
	for _, o := range objs {
		switch v := o.(type) {
		case *autoscalingv2.HorizontalPodAutoscaler:
			continue
		case *appsv1.Deployment:
			v.Spec.Replicas = ptr(int32(0))
		case *appsv1.StatefulSet:
			v.Spec.Replicas = ptr(int32(0))
		}
		out = append(out, o)
	}
	return out
}

// Wake implements Sleeper: one pod.
func (NodeServer) Wake(objs []client.Object) []client.Object {
	for _, o := range objs {
		switch v := o.(type) {
		case *appsv1.Deployment:
			if v.Spec.Replicas != nil && *v.Spec.Replicas == 0 {
				v.Spec.Replicas = ptr(int32(1))
			}
		case *appsv1.StatefulSet:
			if v.Spec.Replicas != nil && *v.Spec.Replicas == 0 {
				v.Spec.Replicas = ptr(int32(1))
			}
		}
	}
	return objs
}

// Ready implements Driver. It looks at the live Deployment (a SQLite app's
// StatefulSet) and the pods of the new release.
func (d NodeServer) Ready(in Input, live Live) Readiness {
	var r rollout
	for _, o := range live.Objects {
		switch v := o.(type) {
		case *appsv1.Deployment:
			if v != nil {
				r = deploymentRollout(v)
			}
		case *appsv1.StatefulSet:
			if v != nil {
				r = statefulSetRollout(v)
			}
		}
	}
	if !r.found {
		return Readiness{Message: "Deployment not created yet"}
	}
	if in.Release == nil {
		return Readiness{Message: "no release"}
	}
	rel := in.Release.Spec.ID
	if r.release != rel {
		return Readiness{Message: "Deployment does not run release " + rel + " yet"}
	}
	var readyPods int32
	restarts := d.CrashLoopRestarts
	if restarts <= 0 {
		restarts = 3
	}
	for _, o := range live.Pods {
		p, ok := o.(*corev1.Pod)
		if !ok || p.Labels[v1alpha1.LabelRelease] != rel || p.DeletionTimestamp != nil {
			continue
		}
		if podReady(p) {
			readyPods++
		}
		// A SQLite app's restore or migrate init container fails the pod
		// before the app starts.
		for _, cs := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
			if w := cs.State.Waiting; w != nil && w.Reason == "CrashLoopBackOff" && cs.RestartCount >= restarts {
				msg := fmt.Sprintf("pod %s is crash-looping (%d restarts)", p.Name, cs.RestartCount)
				if t := cs.LastTerminationState.Terminated; t != nil {
					msg += fmt.Sprintf(": %s exit code %d", cs.Name, t.ExitCode)
					if t.Message != "" {
						msg += ": " + lastLine(t.Message)
					}
				}
				return Readiness{Failed: true, Reason: "crash_loop", Message: msg, ReadyReplicas: readyPods}
			}
		}
	}
	if r.observed < r.generation {
		return Readiness{Message: "rollout not observed yet", ReadyReplicas: readyPods}
	}
	if r.deadlineMsg != "" {
		return Readiness{Failed: true, Reason: "readiness_timeout", Message: r.deadlineMsg, ReadyReplicas: readyPods}
	}
	want := r.want
	s := r
	if want == 0 {
		if s.replicas == 0 {
			return Readiness{Ready: true, Message: "asleep"}
		}
		return Readiness{Message: "scaling to zero", ReadyReplicas: readyPods}
	}
	if s.updated >= want && s.available >= want && s.replicas == s.updated {
		return Readiness{Ready: true, Message: fmt.Sprintf("%d/%d pods ready", s.ready, want), ReadyReplicas: s.ready}
	}
	return Readiness{Message: fmt.Sprintf("rolling out: %d/%d new pods ready", readyPods, want), ReadyReplicas: readyPods}
}

// rollout is what Ready reads of a Deployment or StatefulSet.
type rollout struct {
	found   bool
	release string
	// generation and observed generation.
	generation, observed int64
	want                 int32
	replicas, updated    int32
	available, ready     int32
	// deadlineMsg is set once a Deployment's progress deadline has passed.
	deadlineMsg string
}

func deploymentRollout(dep *appsv1.Deployment) rollout {
	r := rollout{found: true, release: dep.Spec.Template.Labels[v1alpha1.LabelRelease], generation: dep.Generation,
		observed: dep.Status.ObservedGeneration, want: 1, replicas: dep.Status.Replicas, updated: dep.Status.UpdatedReplicas,
		available: dep.Status.AvailableReplicas, ready: dep.Status.ReadyReplicas}
	if dep.Spec.Replicas != nil {
		r.want = *dep.Spec.Replicas
	}
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			r.deadlineMsg = c.Message
		}
	}
	return r
}

func statefulSetRollout(sts *appsv1.StatefulSet) rollout {
	r := rollout{found: true, release: sts.Spec.Template.Labels[v1alpha1.LabelRelease], generation: sts.Generation,
		observed: sts.Status.ObservedGeneration, want: 1, replicas: sts.Status.Replicas, updated: sts.Status.UpdatedReplicas,
		available: sts.Status.AvailableReplicas, ready: sts.Status.ReadyReplicas}
	if sts.Spec.Replicas != nil {
		r.want = *sts.Spec.Replicas
	}
	return r
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func lastLine(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == ' ') {
		s = s[:len(s)-1]
	}
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '\n' {
			s = s[i+1:]
			break
		}
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// Endpoints implements Driver: the environment's Service.
func (NodeServer) Endpoints(in Input) []Endpoint {
	return []Endpoint{{Namespace: in.Environment.Namespace, Name: in.Environment.Name, Port: ServicePort}}
}

func mustQuantity(s string) resource.Quantity { return resource.MustParse(s) }

func ptr[T any](v T) *T { return &v }
