// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// VolumeName is the volumeClaimTemplate (and mount) of a stateful app.
const VolumeName = "data"

// ErrOverStorageQuota means the volumes asked for do not fit the team's
// storage quota; the environment reports it as RenderFailed.
var ErrOverStorageQuota = errors.New("workload: stateful storage")

// ErrStatefulSQLite means a stateful release in an environment that also
// asked for a SQLite database: both own the pod's storage.
var ErrStatefulSQLite = errors.New("workload: a stateful app cannot also use the managed SQLite database")

// Stateful is the stateful driver (WP-29): a server (built like a
// node-server, or a prebuilt image) with a persistent volume per replica,
// run as a StatefulSet behind the same Service and route as node-server.
//
//   - Identity and order: a headless Service names the pods (<env>-0, ...)
//     and they roll out one at a time (OrderedReady, RollingUpdate).
//   - Volumes: one PVC per replica from a volumeClaimTemplate, sized by
//     ployd.toml and refused when all replicas' volumes exceed the team's storage quota, in the install's
//     StorageClass. They hold the data across releases, so a rollback is a
//     release switch.
//   - Retention: a preview's PVCs are deleted with the StatefulSet (and so
//     with the preview's Environment); production's are kept, so removing
//     or recreating the StatefulSet never loses data.
//   - No scale-to-zero: it is not a Sleeper, so previews never sleep and
//     no HPA scales it.
type Stateful struct {
	// NodeServer renders the Service, route and pod; not embedded, so the
	// driver does not inherit its Sleeper methods.
	NodeServer NodeServer
}

// Type implements Driver.
func (Stateful) Type() v1alpha1.WorkloadType { return v1alpha1.WorkloadStateful }

// Kinds implements Driver.
func (d Stateful) Kinds() []client.Object { return d.NodeServer.Kinds() }

// Endpoints implements Driver.
func (d Stateful) Endpoints(in Input) []Endpoint { return d.NodeServer.Endpoints(in) }

// Ready implements Driver: the StatefulSet rolls out pod by pod.
func (d Stateful) Ready(in Input, live Live) Readiness { return d.NodeServer.Ready(in, live) }

// HeadlessSuffix names the governing Service (<environment>-headless).
const HeadlessSuffix = "-headless"

// Render implements Driver: node-server's objects, with the Deployment
// replaced by a StatefulSet of the same pod plus the volume.
func (d Stateful) Render(in Input) ([]client.Object, error) {
	if in.Release == nil || in.Release.Spec.Workload.Stateful == nil || in.Release.Spec.Workload.Stateful.Image == "" {
		return nil, ErrNoImage
	}
	if in.Features.SQLite {
		return nil, ErrStatefulSQLite
	}
	w := in.Release.Spec.Workload.Stateful
	size, err := resource.ParseQuantity(w.Size)
	if err != nil || w.MountPath == "" {
		return nil, fmt.Errorf("workload: stateful release needs a size and mount path: %q %q", w.Size, w.MountPath)
	}
	n := max(w.Replicas, 1)
	if q, err := resource.ParseQuantity(in.Storage.Quota); in.Storage.Quota != "" && err == nil {
		// Every replica has its own volume, and the quota counts them all.
		if total := size.Value() * int64(n); total > q.Value() {
			return nil, fmt.Errorf("%w: volume %s × %d replicas exceeds the team storage quota %s",
				ErrOverStorageQuota, w.Size, n, in.Storage.Quota)
		}
	}
	rel := in.Release.DeepCopy()
	rel.Spec.Workload.NodeServer = &v1alpha1.NodeServerWorkload{Image: w.Image, Command: w.Command, Port: w.Port,
		HealthPath: w.HealthPath, TerminationGracePeriodSeconds: w.TerminationGracePeriodSeconds,
		RouteTimeoutSeconds: w.RouteTimeoutSeconds}
	nin := in
	nin.Release = rel
	nin.Scaling.HPA = false
	objs, err := d.NodeServer.Render(nin)
	if err != nil {
		return nil, err
	}
	retain := appsv1.RetainPersistentVolumeClaimRetentionPolicyType
	whenDeleted := retain
	if in.Environment.Spec.Kind == v1alpha1.EnvironmentPreview {
		whenDeleted = appsv1.DeletePersistentVolumeClaimRetentionPolicyType
	}
	var class *string
	if in.Storage.Class != "" {
		class = &in.Storage.Class
	}
	env := in.Environment
	for i, o := range objs {
		dep, ok := o.(*appsv1.Deployment)
		if !ok {
			continue
		}
		tpl := dep.Spec.Template
		app := &tpl.Spec.Containers[0]
		app.VolumeMounts = append(app.VolumeMounts, corev1.VolumeMount{Name: VolumeName, MountPath: w.MountPath})
		objs[i] = &appsv1.StatefulSet{
			TypeMeta:   dep.TypeMeta,
			ObjectMeta: dep.ObjectMeta,
			Spec: appsv1.StatefulSetSpec{
				Replicas:             ptr(n),
				ServiceName:          env.Name + HeadlessSuffix,
				PodManagementPolicy:  appsv1.OrderedReadyPodManagement,
				UpdateStrategy:       appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType},
				RevisionHistoryLimit: ptr(int32(3)),
				Selector:             dep.Spec.Selector,
				Template:             tpl,
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
					ObjectMeta: metav1.ObjectMeta{Name: VolumeName, Labels: Labels(in, "")},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						StorageClassName: class,
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
					},
				}},
				PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
					WhenDeleted: whenDeleted, WhenScaled: retain},
			},
		}
		break
	}
	return append(objs, d.headless(in)), nil
}

// headless is the StatefulSet's governing Service: stable per-pod DNS names.
func (d Stateful) headless(in Input) *corev1.Service {
	env := in.Environment
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name + HeadlessSuffix, Labels: Labels(in, "")},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone, Selector: Selector(in), PublishNotReadyAddresses: true,
			Ports: []corev1.ServicePort{{Name: "http", Port: ServicePort, TargetPort: intstr.FromString("http"),
				Protocol: corev1.ProtocolTCP}},
		},
	}
}
