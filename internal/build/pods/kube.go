// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package pods

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Labels on build pods (shared contract labels plus the build's own).
const (
	LabelTeam        = "ployd.dev/team"
	LabelProject     = "ployd.dev/project"
	LabelEnvironment = "ployd.dev/environment"
	LabelRelease     = "ployd.dev/release"
	LabelBuild       = "ployd.dev/build"
	LabelManagedBy   = "app.kubernetes.io/managed-by"
	LabelComponent   = "app.kubernetes.io/component"
	// ComponentBuild marks build pods; the NetworkPolicy selects on it.
	ComponentBuild = "build"
)

// Paths inside the build container.
const (
	WorkspaceDir  = "/workspace"
	CacheDir      = "/cache"
	SecretsDir    = "/var/run/ployd" //nolint:gosec // a mount path, not a credential
	ContainerName = "build"
	// AgentPath is the in-pod driver baked into the builder image.
	AgentPath = "/usr/local/bin/ployd-build-agent"
	// HelperContainer holds the source token and the object storage keys
	// of an SPA build; CtlDir is where the build container asks it for
	// work, HelperDir its private scratch space.
	HelperContainer = "helper"
	CtlDir          = "/ctl"
	HelperDir       = "/helper"
)

// Cache volume kinds.
const (
	// CachePVC keeps each project's cache on a PersistentVolumeClaim of its
	// own (on local NVMe with a node-local storage class, which also pins the
	// project to the node holding its cache). Works under the builds
	// namespace's PodSecurity "baseline".
	CachePVC = "pvc"
	// CacheHostPath is build.md's literal design: /var/lib/ployd/cache/
	// <project-id> on the node. hostPath volumes are refused by PodSecurity
	// baseline and restricted, so it needs the builds namespace at
	// "privileged" and the directory writable by the build user.
	CacheHostPath = "hostPath"
	// CacheEmptyDir keeps nothing between builds.
	CacheEmptyDir = "emptyDir"
)

// Config is how Kube places and shapes build pods.
type Config struct {
	Namespace string
	// NodeSelector picks builder nodes (e.g. ployd.dev/builder=true); empty
	// means any schedulable node.
	NodeSelector map[string]string
	Tolerations  []corev1.Toleration
	// CacheType is CachePVC (default), CacheHostPath or CacheEmptyDir.
	CacheType         string
	CacheStorageClass string // PVC storage class; empty is the default class
	CacheSize         string // PVC size; default 20Gi
	HostPathRoot      string // default /var/lib/ployd/cache
	// UID runs the build (the node image's "node" user, 1000).
	UID int64
	// ImagePullPolicy for the builder image (IfNotPresent by default).
	ImagePullPolicy corev1.PullPolicy
	// WorkspaceSizeLimit bounds the workspace emptyDir (default 20Gi).
	WorkspaceSizeLimit string
	// BuildKitImage is the rootless BuildKit sidecar of server builds
	// (DefaultBuildKitImage).
	BuildKitImage string
	// RailpackFrontend is the Railpack BuildKit frontend image; empty is
	// the agent's pinned default.
	RailpackFrontend string
}

// Server builds (WP-13): a rootless BuildKit sidecar per build pod.
const (
	DefaultBuildKitImage = "moby/buildkit:v0.35.1-rootless"
	BuildKitContainer    = "buildkitd"
	BuildKitSocketDir    = "/run/buildkit"
	BuildKitAddr         = "unix://" + BuildKitSocketDir + "/buildkitd.sock"
	// BuildKitRoot is BuildKit's state on the project's cache volume, so
	// layer and mount caches survive between the project's builds.
	BuildKitRoot = CacheDir + "/buildkit"
	// DockerConfigDir holds registry push credentials for buildctl.
	DockerConfigDir = SecretsDir + "/registry"
	// agentMemoryMiB is the agent container's memory in a server build:
	// it only runs railpack prepare and buildctl; the build runs in
	// BuildKit, which gets the build's memory.
	agentMemoryMiB = 512
)

// Kube is the Runner on a cluster: a controller-runtime client for pods,
// secrets, PVCs and nodes, and the typed core client for log streams.
type Kube struct {
	Client    client.Client
	LogClient corev1client.PodsGetter
	Config    Config
	Now       func() time.Time
}

func (k *Kube) cfg() Config {
	c := k.Config
	if c.CacheType == "" {
		c.CacheType = CachePVC
	}
	if c.CacheSize == "" {
		c.CacheSize = "20Gi"
	}
	if c.HostPathRoot == "" {
		c.HostPathRoot = "/var/lib/ployd/cache"
	}
	if c.UID == 0 {
		c.UID = 1000
	}
	if c.ImagePullPolicy == "" {
		c.ImagePullPolicy = corev1.PullIfNotPresent
	}
	if c.WorkspaceSizeLimit == "" {
		c.WorkspaceSizeLimit = "20Gi"
	}
	if c.BuildKitImage == "" {
		c.BuildKitImage = DefaultBuildKitImage
	}
	return c
}

func (k *Kube) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

// PodName is the pod of a build attempt: the build id with "-" for "_",
// then the attempt.
func PodName(buildID string, attempt int) string {
	return strings.ReplaceAll(buildID, "_", "-") + "-" + strconv.Itoa(attempt)
}

// CacheClaimName is a project's cache PVC.
func CacheClaimName(projectID string) string {
	return "cache-" + strings.ReplaceAll(projectID, "_", "-")
}

// Secret keys.
const (
	keyToken    = "source-token"
	keyS3Access = "s3-access-key-id"
	keyS3Secret = "s3-secret-access-key"
	envPrefix   = "env."
)

// Objects returns the pod and Secret of an attempt. node is the preferred
// builder (consistent-hash placement; may be empty). The Secret's owner
// reference to the pod is set by Start once the pod has a UID.
func (k *Kube) Objects(s Spec, node string) (*corev1.Pod, *corev1.Secret, error) {
	c := k.cfg()
	name := PodName(s.BuildID, s.Attempt)
	lbl := map[string]string{
		LabelTeam: s.TeamID, LabelProject: s.ProjectID, LabelRelease: s.ReleaseID, LabelBuild: s.BuildID,
		LabelManagedBy: "ployd", LabelComponent: ComponentBuild,
	}
	if s.EnvironmentID != "" {
		lbl[LabelEnvironment] = s.EnvironmentID
	}
	mem, err := resource.ParseQuantity(strconv.Itoa(s.MemoryMiB) + "Mi")
	if err != nil || s.MemoryMiB <= 0 {
		return nil, nil, fmt.Errorf("pods: memory %d MiB", s.MemoryMiB)
	}
	cpu, err := resource.ParseQuantity(defaultStr(s.CPU, "1"))
	if err != nil {
		return nil, nil, fmt.Errorf("pods: cpu %q: %w", s.CPU, err)
	}
	res := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: mem},
	}
	if s.CPULimit != "" {
		l, err := resource.ParseQuantity(s.CPULimit)
		if err != nil {
			return nil, nil, fmt.Errorf("pods: cpu limit %q: %w", s.CPULimit, err)
		}
		res.Limits[corev1.ResourceCPU] = l
	}

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.Namespace, Labels: lbl},
		Type:       corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			keyToken:    []byte(s.Token),
			keyS3Access: []byte(s.S3.AccessKey),
			keyS3Secret: []byte(s.S3.SecretKey),
		},
	}
	envItems := []corev1.KeyToPath{}
	names := make([]string, 0, len(s.BuildEnv))
	for n := range s.BuildEnv {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		sec.Data[envPrefix+n] = []byte(s.BuildEnv[n])
		envItems = append(envItems, corev1.KeyToPath{Key: envPrefix + n, Path: n})
	}

	secretVol := func(vol string, items []corev1.KeyToPath) corev1.Volume {
		return corev1.Volume{Name: vol, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: name, Items: items, DefaultMode: ref[int32](0o400)}}}
	}
	wsLimit := resource.MustParse(c.WorkspaceSizeLimit)
	vols := []corev1.Volume{
		{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &wsLimit}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		secretVol("source", []corev1.KeyToPath{{Key: keyToken, Path: "token"}}),
		secretVol("s3", []corev1.KeyToPath{{Key: keyS3Access, Path: "access-key-id"}, {Key: keyS3Secret, Path: "secret-access-key"}}),
	}
	mounts := []corev1.VolumeMount{
		{Name: "workspace", MountPath: WorkspaceDir},
		{Name: "tmp", MountPath: "/tmp"},
		{Name: "cache", MountPath: CacheDir},
	}
	// The source token and the object storage keys. A server build's agent
	// runs only our own tools (the repo's code runs in BuildKit), so it
	// holds them; an SPA build runs the repo's install and build commands
	// in this container, so a helper container holds them instead.
	secretMounts := []corev1.VolumeMount{
		{Name: "source", MountPath: SecretsDir + "/source", ReadOnly: true},
		{Name: "s3", MountPath: SecretsDir + "/s3", ReadOnly: true},
	}
	if len(envItems) > 0 {
		vols = append(vols, secretVol("env", envItems))
		mounts = append(mounts, corev1.VolumeMount{Name: "env", MountPath: SecretsDir + "/env", ReadOnly: true})
	}
	cacheType := c.CacheType
	if len(s.AvoidNodes) > 0 && cacheType == CachePVC {
		// A node-local cache volume is stuck on the lost node: retry
		// without the cache.
		cacheType = CacheEmptyDir
	}
	switch cacheType {
	case CachePVC:
		vols = append(vols, corev1.Volume{Name: "cache", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: CacheClaimName(s.ProjectID)}}})
	case CacheHostPath:
		vols = append(vols, corev1.Volume{Name: "cache", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
			Path: strings.TrimSuffix(c.HostPathRoot, "/") + "/" + s.ProjectID, Type: ref(corev1.HostPathDirectoryOrCreate)}}})
	default:
		vols = append(vols, corev1.Volume{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}

	env := []corev1.EnvVar{
		{Name: "PLOYD_BUILD_ID", Value: s.BuildID},
		{Name: "PLOYD_RELEASE_ID", Value: s.ReleaseID},
		{Name: "PLOYD_SOURCE_URL", Value: s.SourceURL},
		{Name: "PLOYD_BUILD_PLAN", Value: s.Plan},
		{Name: "PLOYD_S3_ENDPOINT", Value: s.S3.Endpoint},
		{Name: "PLOYD_S3_BUCKET", Value: s.S3.Bucket},
		{Name: "PLOYD_S3_REGION", Value: s.S3.Region},
		{Name: "PLOYD_WORKSPACE", Value: WorkspaceDir},
		{Name: "PLOYD_CACHE_DIR", Value: CacheDir},
		{Name: "PLOYD_SECRETS_DIR", Value: SecretsDir},
		{Name: "HOME", Value: WorkspaceDir + "/home"},
	}
	command := []string{AgentPath}
	if len(s.Command) > 0 {
		command = s.Command
	}
	var deadline *int64
	if s.Timeout > 0 {
		deadline = ref(int64(s.Timeout / time.Second))
	}
	var sidecars []corev1.Container
	if s.ServerImage == nil {
		// The helper (a native sidecar) fetches the source and uploads the
		// output on the build container's request over the ctl volume; the
		// build container never mounts the token or the keys.
		vols = append(vols,
			corev1.Volume{Name: "ctl", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			corev1.Volume{Name: "helper", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "ctl", MountPath: CtlDir})
		env = append(env, corev1.EnvVar{Name: "PLOYD_CTL_DIR", Value: CtlDir})
		helperMounts := append([]corev1.VolumeMount{
			{Name: "workspace", MountPath: WorkspaceDir},
			{Name: "ctl", MountPath: CtlDir},
			{Name: "helper", MountPath: HelperDir},
		}, secretMounts...)
		sidecars = append(sidecars, corev1.Container{
			Name: HelperContainer, Image: s.Image, ImagePullPolicy: c.ImagePullPolicy,
			Command: []string{AgentPath, "helper"}, WorkingDir: WorkspaceDir,
			Env: append(append([]corev1.EnvVar{}, env...),
				corev1.EnvVar{Name: "PLOYD_HELPER_DIR", Value: HelperDir}),
			RestartPolicy: ref(corev1.ContainerRestartPolicyAlways),
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
			VolumeMounts:    helperMounts,
			SecurityContext: hardenedContext(c.UID),
		})
	}
	if si := s.ServerImage; si != nil {
		mounts = append(mounts, secretMounts...)
		if si.Ref == "" {
			return nil, nil, errors.New("pods: a server build needs an image reference")
		}
		env = append(env, corev1.EnvVar{Name: "PLOYD_IMAGE_REF", Value: si.Ref},
			corev1.EnvVar{Name: "PLOYD_BUILDKIT_ADDR", Value: BuildKitAddr},
			corev1.EnvVar{Name: "PLOYD_REGISTRY_INSECURE", Value: strconv.FormatBool(si.Insecure)},
			corev1.EnvVar{Name: "PLOYD_PROJECT_ID", Value: s.ProjectID})
		if c.RailpackFrontend != "" {
			env = append(env, corev1.EnvVar{Name: "PLOYD_RAILPACK_FRONTEND", Value: c.RailpackFrontend})
		}
		vols = append(vols, corev1.Volume{Name: "buildkit-run", VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "buildkit-run", MountPath: BuildKitSocketDir})
		if si.AuthSecret != "" {
			vols = append(vols, corev1.Volume{Name: "registry-auth", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: si.AuthSecret, DefaultMode: ref[int32](0o400),
				Items: []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}}}}})
			mounts = append(mounts, corev1.VolumeMount{Name: "registry-auth", MountPath: DockerConfigDir, ReadOnly: true})
			env = append(env, corev1.EnvVar{Name: "PLOYD_DOCKER_CONFIG", Value: DockerConfigDir})
		}
		// The build itself runs in BuildKit: it gets the build's CPU and
		// memory; the agent keeps a small share.
		bkRes := res
		agentMem := resource.MustParse(strconv.Itoa(agentMemoryMiB) + "Mi")
		res = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: agentMem},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: agentMem},
		}
		sidecars = append(sidecars, buildKitSidecar(c, bkRes))
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.Namespace, Labels: lbl},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  ref(false),
			EnableServiceLinks:            ref(false),
			ActiveDeadlineSeconds:         deadline,
			TerminationGracePeriodSeconds: ref[int64](10),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ref(true),
				RunAsUser:      ref(c.UID),
				RunAsGroup:     ref(c.UID),
				FSGroup:        ref(c.UID),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			NodeSelector:   c.NodeSelector,
			Tolerations:    c.Tolerations,
			Affinity:       affinity(node, s.AvoidNodes),
			Volumes:        vols,
			InitContainers: sidecars,
			Containers: []corev1.Container{{
				Name:                     ContainerName,
				Image:                    s.Image,
				ImagePullPolicy:          c.ImagePullPolicy,
				Command:                  command,
				WorkingDir:               WorkspaceDir,
				Env:                      env,
				Resources:                res,
				VolumeMounts:             mounts,
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				SecurityContext:          hardenedContext(c.UID),
			}},
		},
	}
	return pod, sec, nil
}

// buildKitSidecar is rootless buildkitd as a native sidecar (an init
// container that keeps running; the pod ends when the build container
// does). Rootless BuildKit needs user namespaces, which the runtime's
// default seccomp and AppArmor profiles refuse, so this one container runs
// them Unconfined: still non-root (uid 1000), no added capabilities, no
// host namespaces or mounts, no service account token, no Kubernetes API (NetworkPolicy). That is why
// the builds namespace runs PodSecurity "privileged" when server builds
// are on (charts/ployd/templates/namespaces.yaml). No process sandbox
// (--oci-worker-no-process-sandbox): build steps share the sidecar's PID
// namespace, which only ever holds this one build.
func buildKitSidecar(c Config, res corev1.ResourceRequirements) corev1.Container {
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
			Command: []string{"buildctl", "--addr", BuildKitAddr, "debug", "workers"}}},
		PeriodSeconds: 1, FailureThreshold: 120, TimeoutSeconds: 5,
	}
	return corev1.Container{
		Name:            BuildKitContainer,
		Image:           c.BuildKitImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		RestartPolicy:   ref(corev1.ContainerRestartPolicyAlways),
		Args: []string{"--addr", BuildKitAddr, "--root", BuildKitRoot, "--oci-worker-no-process-sandbox",
			"--oci-worker-gc", "--oci-worker-gc-keepstorage", "10000"},
		Resources:    res,
		StartupProbe: probe,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "buildkit-run", MountPath: BuildKitSocketDir},
			{Name: "cache", MountPath: CacheDir},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot: ref(true),
			RunAsUser:    ref[int64](1000),
			RunAsGroup:   ref[int64](1000),
			// No capability is added. The bounding set is left alone and
			// privilege escalation allowed because rootlesskit's
			// newuidmap/newgidmap need their file capabilities to map
			// the user namespace.
			SeccompProfile:  &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
			AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
		},
	}
}

func hardenedContext(uid int64) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             ref(true),
		RunAsUser:                ref(uid),
		AllowPrivilegeEscalation: ref(false),
		ReadOnlyRootFilesystem:   ref(true),
		Privileged:               ref(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func defaultStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// affinity prefers node (the project's builder by consistent hashing) and
// refuses avoid (nodes a lost attempt ran on).
func affinity(node string, avoid []string) *corev1.Affinity {
	if node == "" && len(avoid) == 0 {
		return nil
	}
	na := &corev1.NodeAffinity{}
	if node != "" {
		na.PreferredDuringSchedulingIgnoredDuringExecution = []corev1.PreferredSchedulingTerm{{
			Weight: 100,
			Preference: corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}},
		}}
	}
	if len(avoid) > 0 {
		na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpNotIn, Values: avoid}}}}}
	}
	return &corev1.Affinity{NodeAffinity: na}
}

// PickNode chooses the builder node for project by rendezvous hashing over
// the ready, schedulable builder nodes not in avoid, so a project lands on
// the same node (and its cache) build after build. "" when none qualifies.
func PickNode(nodes []corev1.Node, projectID string, avoid []string) string {
	best, bestScore := "", uint64(0)
	for _, n := range nodes {
		if n.Spec.Unschedulable || !nodeReady(&n) || contains(avoid, hostname(&n)) {
			continue
		}
		h := sha256.Sum256([]byte(projectID + "\x00" + hostname(&n)))
		if s := binary.BigEndian.Uint64(h[:8]); best == "" || s > bestScore {
			best, bestScore = hostname(&n), s
		}
	}
	return best
}

func hostname(n *corev1.Node) string {
	if h := n.Labels[corev1.LabelHostname]; h != "" {
		return h
	}
	return n.Name
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// Start creates the attempt's cache claim (if missing), pod and Secret.
func (k *Kube) Start(ctx context.Context, s Spec) (string, error) {
	c := k.cfg()
	name := PodName(s.BuildID, s.Attempt)
	var existing corev1.Pod
	if err := k.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: name}, &existing); err == nil {
		// A crash between creating the pod and its Secret leaves a pod
		// that waits for the Secret forever: create it again.
		_, sec, err := k.Objects(s, "")
		if err != nil {
			return "", err
		}
		return name, k.createSecret(ctx, sec, &existing)
	} else if !apierrors.IsNotFound(err) {
		return "", err
	}
	var nodes corev1.NodeList
	opts := []client.ListOption{}
	if len(c.NodeSelector) > 0 {
		opts = append(opts, client.MatchingLabelsSelector{Selector: labels.SelectorFromSet(c.NodeSelector)})
	}
	node := ""
	if err := k.Client.List(ctx, &nodes, opts...); err == nil {
		node = PickNode(nodes.Items, s.ProjectID, s.AvoidNodes)
	}
	pod, sec, err := k.Objects(s, node)
	if err != nil {
		return "", err
	}
	if c.CacheType == CachePVC && len(s.AvoidNodes) == 0 {
		if err := k.ensureClaim(ctx, s, c); err != nil {
			return "", err
		}
	}
	if err := k.Client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("pods: create pod %s: %w", name, err)
	}
	if err := k.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		return "", err
	}
	// Owned by the pod, so deleting the pod deletes the secrets too. The pod
	// waits in ContainerCreating until the Secret exists.
	if err := k.createSecret(ctx, sec, pod); err != nil {
		_ = k.Client.Delete(ctx, pod)
		return "", err
	}
	return name, nil
}

// createSecret creates an attempt's Secret, owned by its pod; one that
// exists already is fine.
func (k *Kube) createSecret(ctx context.Context, sec *corev1.Secret, pod *corev1.Pod) error {
	sec.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID,
		Controller: ref(true), BlockOwnerDeletion: ref(false)}}
	if err := k.Client.Create(ctx, sec); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("pods: create secret %s: %w", sec.Name, err)
	}
	return nil
}

func (k *Kube) ensureClaim(ctx context.Context, s Spec, c Config) error {
	size, err := resource.ParseQuantity(c.CacheSize)
	if err != nil {
		return fmt.Errorf("pods: cache size %q: %w", c.CacheSize, err)
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: CacheClaimName(s.ProjectID), Namespace: c.Namespace, Labels: map[string]string{
			LabelTeam: s.TeamID, LabelProject: s.ProjectID, LabelManagedBy: "ployd", LabelComponent: "build-cache"}},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
		},
	}
	if c.CacheStorageClass != "" {
		pvc.Spec.StorageClassName = ref(c.CacheStorageClass)
	}
	if err := k.Client.Create(ctx, pvc); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("pods: create cache claim: %w", err)
	}
	return nil
}

// NodeLostAfter is how long a node may be NotReady before its builds count
// as lost.
const NodeLostAfter = 60 * time.Second

// State reads the pod and its node.
func (k *Kube) State(ctx context.Context, name string) (State, error) {
	var pod corev1.Pod
	if err := k.Client.Get(ctx, client.ObjectKey{Namespace: k.cfg().Namespace, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return State{Phase: Lost, Reason: ReasonLost, Message: "the build pod was deleted"}, nil
		}
		return State{}, err
	}
	st := StateOf(&pod)
	if st.Phase == Running || st.Phase == Pending {
		if pod.Spec.NodeName != "" {
			var n corev1.Node
			err := k.Client.Get(ctx, client.ObjectKey{Name: pod.Spec.NodeName}, &n)
			switch {
			case apierrors.IsNotFound(err):
				return State{Phase: Lost, Node: pod.Spec.NodeName, Reason: ReasonLost, Message: "node " + pod.Spec.NodeName + " is gone"}, nil
			case err == nil:
				for _, c := range n.Status.Conditions {
					if c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue && k.now().Sub(c.LastTransitionTime.Time) > NodeLostAfter {
						return State{Phase: Lost, Node: pod.Spec.NodeName, Reason: ReasonLost,
							Message: "node " + pod.Spec.NodeName + " is not ready"}, nil
					}
				}
			}
		}
	}
	return st, nil
}

// StateOf maps a pod's status to a State.
func StateOf(pod *corev1.Pod) State {
	st := State{Node: pod.Spec.NodeName}
	if pod.DeletionTimestamp != nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		st.Phase, st.Reason, st.Message = Lost, ReasonLost, "the build pod is being deleted"
		return st
	}
	switch pod.Status.Reason {
	case "Evicted", "Preempting", "NodeLost", "Terminated", "UnexpectedAdmissionError", "NodeShutdown":
		st.Phase, st.Reason, st.Message = Lost, ReasonLost, "pod "+strings.ToLower(pod.Status.Reason)+": "+pod.Status.Message
		return st
	case "DeadlineExceeded":
		st.Phase, st.Reason, st.Message = Failed, ReasonTimedOut, "the build ran past its time limit"
		return st
	}
	var term *corev1.ContainerStateTerminated
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == ContainerName && cs.State.Terminated != nil {
			term = cs.State.Terminated
		}
	}
	switch pod.Status.Phase {
	case corev1.PodPending:
		st.Phase, st.Message = Pending, pendingMessage(pod)
	case corev1.PodRunning:
		st.Phase = Running
	case corev1.PodSucceeded:
		st.Phase = Succeeded
		if term != nil {
			st.Result = strings.TrimSpace(term.Message)
		}
	case corev1.PodFailed:
		st.Phase, st.Reason = Failed, ReasonError
		if term != nil {
			st.ExitCode = term.ExitCode
			st.Message = lastLine(term.Message)
			if term.Reason == "OOMKilled" {
				st.Reason, st.Message = ReasonOutOfMemory, "the build ran out of memory"
			}
		}
		if st.Message == "" {
			st.Message = pod.Status.Message
		}
	default: // Unknown: the node stopped reporting.
		st.Phase, st.Reason, st.Message = Lost, ReasonLost, "the build pod's node stopped reporting"
	}
	return st
}

// pendingMessage says why a pod is not running: the scheduler's verdict
// (Unschedulable, with "Insufficient memory" and the like), else what a
// container is waiting for (ImagePullBackOff, ContainerCreating).
func pendingMessage(pod *corev1.Pod) string {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return strings.TrimSpace(c.Reason + ": " + c.Message)
		}
	}
	all := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, cs := range all {
		if w := cs.State.Waiting; w != nil && w.Reason != "" {
			return strings.TrimSpace(cs.Name + " " + w.Reason + ": " + w.Message)
		}
	}
	return ""
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 500 {
		s = s[:500]
	}
	return s
}

// Logs streams the build container's log.
func (k *Kube) Logs(ctx context.Context, name string, follow bool) (io.ReadCloser, error) {
	if k.LogClient == nil {
		return nil, errors.New("pods: no log client")
	}
	return k.LogClient.Pods(k.cfg().Namespace).GetLogs(name, &corev1.PodLogOptions{Container: ContainerName, Follow: follow}).Stream(ctx)
}

// Delete removes the build's pods (their Secrets are owned by them, and are
// deleted explicitly too in case the garbage collector is slow).
func (k *Kube) Delete(ctx context.Context, buildID string) error {
	ns := k.cfg().Namespace
	sel := client.MatchingLabels{LabelBuild: buildID, LabelComponent: ComponentBuild}
	bg := client.PropagationPolicy(metav1.DeletePropagationBackground)
	if err := k.Client.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns), sel, bg); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err := k.Client.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(ns), sel); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func ref[T any](v T) *T { return &v }
