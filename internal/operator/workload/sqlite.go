// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workload

import (
	"errors"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// SQLite apps (WP-21, D9): a SQLite file per environment, kept alive by
// Litestream, which streams its WAL to object storage (db/<project>/<env>/)
// at least once a second and restores it when a pod starts.
//
// The environment runs as a StatefulSet of one pod (a Deployment's rolling
// update would run two pods on the same replica path). The file lives in an
// emptyDir: the replica is the durable copy, so a deleted pod, a drained
// node and a woken preview all start the same way, by restoring. The
// StatefulSet replaces its pod (old pod gone, then the new one), and the
// app is never autoscaled.
//
// Pod, in order:
//
//   - init install: copies this binary (ployd-operator) into a volume, so
//     the Litestream image can run it as the guard;
//   - init restore: litestream restore into the file unless it exists. A
//     preview with no replica yet may start from production's replica (when
//     the project allows), else empty; a requested point-in-time restore
//     (Environment spec.databaseRestoreTo) restores to that time and fails
//     loudly if there is no replica;
//   - sidecar litestream (a native sidecar: it stops after the app, so the
//     last writes are flushed): the guard takes the Lease <env>-sqlite and
//     only then runs `litestream replicate`; it stops replicating when it
//     loses the Lease, and its /leader endpoint is the sidecar's startup
//     and readiness probe, so a second pod (scale-up) never starts the app;
//   - init migrate: the pre-deploy command on the new release's image, on
//     the restored file, before the app starts (Features.PreDeploy);
//   - app, with DATABASE_URL=file:/data/app.db.
//
// Command jobs exec into the running pod instead of getting a pod of their
// own (commandjob.go): a second pod must never write the file.

// SQLite names and paths.
const (
	// SQLiteSuffix names the environment's ServiceAccount, Lease and Secret
	// (<environment>-sqlite).
	SQLiteSuffix = "-sqlite"
	// AnnotationDBSize is the guard's Lease annotation with the file's size
	// in bytes.
	AnnotationDBSize = "ployd.dev/db-size-bytes"
	// SQLitePath is the database file in the app container.
	SQLitePath = "/data/app.db"
	// SQLiteDataDir is where the volume is mounted.
	SQLiteDataDir = "/data"
	// GuardAddr is the guard's listener (/leader).
	GuardAddr = 9101
	// LitestreamSync is the replica's sync interval: a pod killed at any
	// point loses at most about this much (plus the time of one sync).
	LitestreamSync = time.Second
	// litestreamRetention is how far back a point-in-time restore reaches.
	litestreamRetention = 7 * 24 * time.Hour
	// guardLeaseSeconds and guardRenewSeconds: a pod that cannot renew for
	// guardRenewSeconds stops replicating, before the Lease may be taken
	// over (guardLeaseSeconds).
	guardLeaseSeconds = 15
	// guardMount is where the guard binary lives in the pod.
	guardMount = "/guard"
	// GuardBinary is the guard in the pod.
	GuardBinary = guardMount + "/ployd-operator"
	// restoreFlushSeconds is how long the sidecar's preStop waits after the
	// app is gone, for the last sync (two sync intervals and a margin).
	restoreFlushSeconds = 3
)

// SQLiteConfig is what the driver needs to run SQLite apps; the operator
// fills it from its flags and environment.
type SQLiteConfig struct {
	// LitestreamImage is the pinned Litestream image.
	LitestreamImage string
	// GuardImage is ployd-operator's own image (it carries the guard).
	GuardImage string
	// ClusterRole is bound in the team namespace to the environment's
	// ServiceAccount: Leases, and pods/exec for command jobs.
	ClusterRole string
	// The object store the replicas go to (the operator's own S3 settings).
	Endpoint, Bucket, Region, AccessKey, SecretKey string
	// EgressCIDRs are the address ranges the pod may reach besides the
	// internet, past the team namespace's policy: the object store and the
	// Kubernetes API server (the guard's Leases), when they are in private
	// ranges. Empty: no extra policy.
	EgressCIDRs []string
}

// ErrSQLiteNotConfigured means a SQLite app was asked for on an install
// without Litestream or object storage.
var ErrSQLiteNotConfigured = errors.New("workload: SQLite needs --litestream-image, --sqlite-guard-image and object storage")

// SQLiteReplicaPath is the object-store prefix of an environment's replica.
func SQLiteReplicaPath(projectID, environmentID string) string {
	return "db/" + projectID + "/" + environmentID
}

func (d NodeServer) sqlite(in Input, ns *v1alpha1.NodeServerWorkload, port int32) ([]client.Object, error) {
	c := d.SQLite
	if c.LitestreamImage == "" || c.GuardImage == "" || c.Endpoint == "" || c.Bucket == "" {
		return nil, ErrSQLiteNotConfigured
	}
	env := in.Environment
	name := env.Name + SQLiteSuffix
	tpl := d.podTemplate(in, ns, port)
	spec := &tpl.Spec
	app := &spec.Containers[0]

	data := corev1.VolumeMount{Name: "data", MountPath: SQLiteDataDir}
	app.VolumeMounts = append(app.VolumeMounts, data)
	// Set after envFrom's values in the Secret: env wins over envFrom.
	app.Env = append(app.Env, corev1.EnvVar{Name: "DATABASE_URL", Value: "file:" + SQLitePath})

	restoreAt := ""
	if t := env.Spec.DatabaseRestoreTo; t != nil {
		restoreAt = t.UTC().Format(time.RFC3339)
	}
	guardEnv := []corev1.EnvVar{
		{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
		{Name: "POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
		{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
	}
	res := corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: mustQuantity("50m"),
		corev1.ResourceMemory: mustQuantity("64Mi")}, Limits: corev1.ResourceList{corev1.ResourceMemory: mustQuantity("256Mi")}}
	ctr := func(name, image string, cmd ...string) corev1.Container {
		return corev1.Container{Name: name, Image: image, Command: cmd, Resources: res, SecurityContext: RestrictedContainer(),
			TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError}
	}

	install := ctr("guard-install", c.GuardImage, "/app", "sqlite-guard", "install", GuardBinary)
	install.VolumeMounts = []corev1.VolumeMount{{Name: "guard", MountPath: guardMount}}

	restore := ctr("restore", c.LitestreamImage, "/bin/sh", "-c", restoreScript(restoreAt, env.Spec.DatabaseSeedFrom != ""))
	restore.VolumeMounts = []corev1.VolumeMount{data, {Name: "litestream", MountPath: "/etc/litestream", ReadOnly: true}}
	restore.Env = []corev1.EnvVar{HomeEnv}

	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/leader",
		Port: intstr.FromInt32(GuardAddr)}}, PeriodSeconds: 2, FailureThreshold: 3, TimeoutSeconds: 2}
	startup := *probe
	startup.FailureThreshold = 300 // a second pod waits here, not in a restart loop
	sidecar := ctr("litestream", c.LitestreamImage, GuardBinary, "sqlite-guard", "run",
		"--lease", name, "--db", SQLitePath, "--addr", fmt.Sprintf(":%d", GuardAddr),
		"--lease-seconds", fmt.Sprint(guardLeaseSeconds), "--",
		"litestream", "replicate", "-config", "/etc/litestream/litestream.yml")
	sidecar.RestartPolicy = ptr(corev1.ContainerRestartPolicyAlways)
	sidecar.Env = append(guardEnv, HomeEnv)
	sidecar.StartupProbe, sidecar.ReadinessProbe = &startup, probe
	sidecar.Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{
		Command: []string{GuardBinary, "sqlite-guard", "sleep", fmt.Sprint(restoreFlushSeconds)}}}}
	sidecar.VolumeMounts = []corev1.VolumeMount{data, {Name: "guard", MountPath: guardMount, ReadOnly: true},
		{Name: "litestream", MountPath: "/etc/litestream", ReadOnly: true},
		{Name: "kube-api", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true}}

	inits := []corev1.Container{install, restore, sidecar}
	if cmd := in.Features.PreDeploy; cmd != "" {
		mig := *app
		mig.Name = "migrate"
		mig.Command, mig.Args = []string{"/bin/sh", "-c", cmd}, nil
		mig.Ports, mig.ReadinessProbe, mig.Lifecycle = nil, nil, nil
		inits = append(inits, mig)
	}
	spec.InitContainers = inits
	spec.ServiceAccountName = name
	spec.Volumes = []corev1.Volume{
		{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "guard", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "litestream", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name}}},
		{Name: "kube-api", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: ptr(int64(3600))}},
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"},
				Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
			{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{{Path: "namespace",
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}}},
		}}}},
	}
	// The Secret (replica credentials) changes only with the install's
	// config or a restore request: a change rolls the pod.
	if tpl.Annotations == nil {
		tpl.Annotations = map[string]string{}
	}
	tpl.Annotations["ployd.dev/sqlite-restore-to"] = restoreAt

	sts := &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "StatefulSet"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: env.Name, Labels: Labels(in, "")},
		Spec: appsv1.StatefulSetSpec{
			Replicas:            ptr(int32(1)),
			ServiceName:         env.Name,
			PodManagementPolicy: appsv1.OrderedReadyPodManagement,
			// One pod: the update deletes the old pod, then creates the new one.
			UpdateStrategy:       appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType},
			RevisionHistoryLimit: ptr(int32(3)),
			Selector:             &metav1.LabelSelector{MatchLabels: Selector(in)},
			Template:             tpl,
		},
	}
	sa := &corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta:                   metav1.ObjectMeta{Namespace: env.Namespace, Name: name, Labels: Labels(in, "")},
		AutomountServiceAccountToken: ptr(false)}
	rb := &rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: name, Labels: Labels(in, "")},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: c.ClusterRole},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: env.Namespace}}}
	sec := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: name, Labels: Labels(in, "")},
		Type:       corev1.SecretTypeOpaque,
		StringData: map[string]string{"litestream.yml": d.litestreamConfig(in, SQLiteReplicaPath(in.ProjectID, env.Spec.ID), true)}}
	if env.Spec.DatabaseSeedFrom != "" {
		sec.StringData["seed.yml"] = d.litestreamConfig(in, SQLiteReplicaPath(in.ProjectID, env.Spec.DatabaseSeedFrom), false)
	}
	objs := []client.Object{sa, rb, sec, sts}
	if len(c.EgressCIDRs) > 0 {
		// The team namespace's policy applies to every container of the pod
		// (the app's too): only these ranges are added, for this pod.
		var to []networkingv1.NetworkPolicyPeer
		for _, cidr := range c.EgressCIDRs {
			to = append(to, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
		}
		objs = append(objs, &networkingv1.NetworkPolicy{TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: metav1.ObjectMeta{Namespace: env.Namespace, Name: name, Labels: Labels(in, "")},
			Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{MatchLabels: Selector(in)},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      []networkingv1.NetworkPolicyEgressRule{{To: to}}}})
	}
	return objs, nil
}

// restoreScript is the restore init container's program.
func restoreScript(at string, seed bool) string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	if at != "" {
		// A requested restore must find a replica: a missing one fails the pod.
		fmt.Fprintf(&b, "litestream restore -config /etc/litestream/litestream.yml -timestamp %s %s\n", at, SQLitePath)
		return b.String()
	}
	fmt.Fprintf(&b, "litestream restore -config /etc/litestream/litestream.yml -if-db-not-exists -if-replica-exists %s\n", SQLitePath)
	if seed {
		fmt.Fprintf(&b, "[ -f %s ] || litestream restore -config /etc/litestream/seed.yml -if-replica-exists %s\n", SQLitePath, SQLitePath)
	}
	return b.String()
}

// litestreamConfig is a Litestream config for one replica path.
func (d NodeServer) litestreamConfig(_ Input, path string, replicate bool) string {
	c := d.SQLite
	var b strings.Builder
	fmt.Fprintf(&b, "dbs:\n  - path: %s\n    replicas:\n      - type: s3\n        bucket: %q\n        path: %q\n"+
		"        endpoint: %q\n        region: %q\n        force-path-style: true\n        access-key-id: %q\n        secret-access-key: %q\n",
		SQLitePath, c.Bucket, path, c.Endpoint, c.Region, c.AccessKey, c.SecretKey)
	if replicate {
		fmt.Fprintf(&b, "        sync-interval: %s\n        retention: %s\n", LitestreamSync, litestreamRetention)
	}
	return b.String()
}
