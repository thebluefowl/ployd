// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package pods_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thebluefowl/ployd/internal/build/pods"
)

const ns = "ployd-builds"

func spec() pods.Spec {
	return pods.Spec{
		BuildID: "bld_01jx0000000000000000000000", ReleaseID: "rel_01jx0000000000000000000000",
		TeamID: "team_01jx0000000000000000000000", ProjectID: "prj_01jx0000000000000000000000",
		EnvironmentID: "env_01jx0000000000000000000000", Attempt: 1, Image: "ployd.local/ployd-builder:e2e",
		Plan: `{"framework":"vite"}`, SourceURL: "http://github/repos/a/b/tarball/x", Token: "ghs_token",
		BuildEnv: map[string]string{"VITE_KEY": "secret-value"}, S3: pods.S3{Endpoint: "http://s3:8333", Bucket: "ployd",
			Region: "us-east-1", AccessKey: "AK", SecretKey: "SK"},
		CPU: "1", CPULimit: "2", MemoryMiB: 2048, Timeout: 20 * time.Minute,
	}
}

func node(name string, ready bool) *corev1.Node {
	st := corev1.ConditionTrue
	if !ready {
		st = corev1.ConditionFalse
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name, "ployd.dev/builder": "true"}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}}}
}

func newKube(t *testing.T, objs ...client.Object) (*pods.Kube, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &pods.Kube{Client: c, Config: pods.Config{Namespace: ns, NodeSelector: map[string]string{"ployd.dev/builder": "true"}}}, c
}

// The build pod: no service account token, non-root, read-only root, no
// privilege escalation, its own CPU and memory limits, secrets only as
// files from a per-build Secret owned by the pod.
func TestPodSpec(t *testing.T) {
	k, c := newKube(t, node("n1", true), node("n2", true))
	ctx := context.Background()
	name, err := k.Start(ctx, spec())
	if err != nil {
		t.Fatal(err)
	}
	if name != "bld-01jx0000000000000000000000-1" {
		t.Fatalf("pod name %s", name)
	}
	var pod corev1.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		t.Fatal(err)
	}
	ps := pod.Spec
	if ps.AutomountServiceAccountToken == nil || *ps.AutomountServiceAccountToken {
		t.Error("service account token is mounted")
	}
	if ps.EnableServiceLinks == nil || *ps.EnableServiceLinks {
		t.Error("service links enabled")
	}
	if ps.SecurityContext == nil || !*ps.SecurityContext.RunAsNonRoot || *ps.SecurityContext.RunAsUser == 0 {
		t.Error("pod may run as root")
	}
	if ps.RestartPolicy != corev1.RestartPolicyNever || ps.ActiveDeadlineSeconds == nil || *ps.ActiveDeadlineSeconds != 1200 {
		t.Error("restart policy or deadline")
	}
	if len(ps.Containers) != 1 {
		t.Fatal("containers")
	}
	ctr := ps.Containers[0]
	sc := ctr.SecurityContext
	if !*sc.RunAsNonRoot || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem || *sc.Privileged ||
		len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("container security context %+v", sc)
	}
	if ctr.Resources.Limits.Memory().Cmp(resource.MustParse("2048Mi")) != 0 ||
		ctr.Resources.Requests.Memory().Cmp(resource.MustParse("2048Mi")) != 0 ||
		ctr.Resources.Limits.Cpu().Cmp(resource.MustParse("2")) != 0 {
		t.Errorf("resources %+v", ctr.Resources)
	}
	for _, e := range ctr.Env {
		if e.ValueFrom != nil {
			t.Errorf("env %s comes from a secret: secrets must be files", e.Name)
		}
		for _, secret := range []string{"secret-value", "ghs_token", "SK"} {
			if e.Value == secret {
				t.Errorf("secret %s in env %s", secret, e.Name)
			}
		}
	}
	mounted := map[string]bool{}
	for _, m := range ctr.VolumeMounts {
		mounted[m.MountPath] = m.ReadOnly
	}
	if ro, ok := mounted["/var/run/ployd/env"]; !ok || !ro {
		t.Error("env not mounted read-only")
	}
	// The repo's commands run in this container: no token, no S3 keys.
	for _, p := range []string{"/var/run/ployd/source", "/var/run/ployd/s3"} {
		if _, ok := mounted[p]; ok {
			t.Errorf("%s is mounted in the build container", p)
		}
	}
	if len(ps.InitContainers) != 1 || ps.InitContainers[0].Name != pods.HelperContainer ||
		ps.InitContainers[0].RestartPolicy == nil {
		t.Fatalf("init containers %+v", ps.InitContainers)
	}
	hm := map[string]bool{}
	for _, m := range ps.InitContainers[0].VolumeMounts {
		hm[m.MountPath] = m.ReadOnly
	}
	for _, p := range []string{"/var/run/ployd/source", "/var/run/ployd/s3"} {
		if ro, ok := hm[p]; !ok || !ro {
			t.Errorf("helper does not mount %s read-only", p)
		}
	}
	if _, ok := hm["/var/run/ployd/env"]; ok {
		t.Error("the helper mounts the build env")
	}
	for _, v := range ps.Volumes {
		if v.HostPath != nil {
			t.Error("hostPath volume with the pvc cache")
		}
		if v.Name == "cache" && (v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "cache-prj-01jx0000000000000000000000") {
			t.Errorf("cache volume %+v", v)
		}
	}
	if pod.Labels["ployd.dev/project"] != spec().ProjectID || pod.Labels["app.kubernetes.io/managed-by"] != "ployd" ||
		pod.Labels["app.kubernetes.io/component"] != "build" || pod.Labels["ployd.dev/release"] != spec().ReleaseID {
		t.Errorf("labels %v", pod.Labels)
	}
	if a := ps.Affinity; a == nil || a.NodeAffinity == nil || len(a.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Error("no preferred builder node")
	}

	var sec corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &sec); err != nil {
		t.Fatal(err)
	}
	if string(sec.Data["env.VITE_KEY"]) != "secret-value" || string(sec.Data["source-token"]) != "ghs_token" {
		t.Errorf("secret data %v", sec.Data)
	}
	if len(sec.OwnerReferences) != 1 || sec.OwnerReferences[0].Name != name {
		t.Error("secret is not owned by the pod")
	}
	var pvc corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "cache-prj-01jx0000000000000000000000"}, &pvc); err != nil {
		t.Fatal("cache claim:", err)
	}

	// Start again: the same pod.
	if again, err := k.Start(ctx, spec()); err != nil || again != name {
		t.Fatalf("restart: %s %v", again, err)
	}
	if err := k.Delete(ctx, spec().BuildID); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err == nil {
		t.Fatal("pod survives Delete")
	}
}

// A fork build gets no env volume (the scheduler passes no build env).
func TestForkPodHasNoEnv(t *testing.T) {
	k, _ := newKube(t)
	s := spec()
	s.BuildEnv = nil
	pod, sec, err := k.Objects(s, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == "env" {
			t.Fatal("fork build has an env volume")
		}
	}
	for key := range sec.Data {
		if len(key) > 4 && key[:4] == "env." {
			t.Fatal("fork build secret holds env")
		}
	}
}

func TestRetryAvoidsNodeAndDropsLocalCache(t *testing.T) {
	k, _ := newKube(t)
	s := spec()
	s.Attempt, s.AvoidNodes = 2, []string{"n1"}
	pod, _, err := k.Objects(s, "n2")
	if err != nil {
		t.Fatal(err)
	}
	req := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if req == nil || req.NodeSelectorTerms[0].MatchExpressions[0].Operator != corev1.NodeSelectorOpNotIn ||
		req.NodeSelectorTerms[0].MatchExpressions[0].Values[0] != "n1" {
		t.Fatalf("affinity %+v", pod.Spec.Affinity)
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == "cache" && v.EmptyDir == nil {
			t.Fatal("retry kept the node-local cache claim")
		}
	}
}

func TestHostPathCacheIsPerProject(t *testing.T) {
	k, _ := newKube(t)
	k.Config.CacheType = pods.CacheHostPath
	pod, _, err := k.Objects(spec(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == "cache" && (v.HostPath == nil || v.HostPath.Path != "/var/lib/ployd/cache/prj_01jx0000000000000000000000") {
			t.Fatalf("cache %+v", v)
		}
	}
}

func TestPickNode(t *testing.T) {
	nodes := []corev1.Node{*node("a", true), *node("b", true), *node("c", true), *node("d", false)}
	first := pods.PickNode(nodes, "prj_x", nil)
	for range 5 {
		if pods.PickNode(nodes, "prj_x", nil) != first {
			t.Fatal("placement is not stable")
		}
	}
	if first == "d" {
		t.Fatal("picked a not-ready node")
	}
	if got := pods.PickNode(nodes, "prj_x", []string{first}); got == first || got == "" || got == "d" {
		t.Fatalf("avoid: %s", got)
	}
	seen := map[string]bool{}
	for i := range 50 {
		seen[pods.PickNode(nodes, "prj_"+string(rune('a'+i%26))+string(rune('a'+i/26)), nil)] = true
	}
	if len(seen) < 2 {
		t.Fatal("every project on one node")
	}
}

func TestStateOf(t *testing.T) {
	term := func(reason string, code int32) *corev1.Pod {
		return &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
			Name: pods.ContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reason, ExitCode: code, Message: "line1\nnpm ERR! boom"}}}}}}
	}
	cases := []struct {
		pod    *corev1.Pod
		phase  pods.Phase
		reason string
	}{
		{term("OOMKilled", 137), pods.Failed, pods.ReasonOutOfMemory},
		{term("Error", 1), pods.Failed, pods.ReasonError},
		{&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "DeadlineExceeded"}}, pods.Failed, pods.ReasonTimedOut},
		{&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}}, pods.Lost, pods.ReasonLost},
		{&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodUnknown}}, pods.Lost, pods.ReasonLost},
		{&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodSucceeded}}, pods.Succeeded, ""},
		{&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}, pods.Running, ""},
	}
	for i, c := range cases {
		st := pods.StateOf(c.pod)
		if st.Phase != c.phase || st.Reason != c.reason {
			t.Errorf("%d: %+v", i, st)
		}
	}
	if st := pods.StateOf(term("Error", 1)); st.Message != "npm ERR! boom" {
		t.Errorf("message %q", st.Message)
	}
}

func TestStateNodeGoneIsLost(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: ns}, Spec: corev1.PodSpec{NodeName: "gone"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	k, _ := newKube(t, pod)
	st, err := k.State(context.Background(), "p")
	if err != nil || st.Phase != pods.Lost {
		t.Fatalf("%+v %v", st, err)
	}
	st, _ = k.State(context.Background(), "missing")
	if st.Phase != pods.Lost {
		t.Fatalf("deleted pod: %+v", st)
	}
}

// WP-13: a server build pod has a rootless BuildKit native sidecar (the
// build's resources, the cache volume for its state, the socket shared
// with the agent); the agent gets the image reference and a small share;
// build-time values stay in the per-build Secret (files), never in the
// pod spec. SPA pods have no sidecar.
func TestServerBuildPod(t *testing.T) {
	k, _ := newKube(t)
	s := spec()
	s.ServerImage = &pods.ServerImage{Ref: "ployd-registry.ployd-system:5000/acme/api:rel_1", Insecure: true, AuthSecret: "push-creds"}
	pod, sec, err := k.Objects(s, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pod.Spec.InitContainers) != 1 {
		t.Fatalf("init containers %+v", pod.Spec.InitContainers)
	}
	bk := pod.Spec.InitContainers[0]
	if bk.Name != pods.BuildKitContainer || bk.Image != pods.DefaultBuildKitImage || bk.RestartPolicy == nil ||
		*bk.RestartPolicy != corev1.ContainerRestartPolicyAlways || bk.StartupProbe == nil {
		t.Fatalf("sidecar %+v", bk)
	}
	if bk.SecurityContext.RunAsUser == nil || *bk.SecurityContext.RunAsUser != 1000 || bk.SecurityContext.Privileged != nil ||
		bk.SecurityContext.Capabilities != nil {
		t.Fatalf("sidecar security %+v", bk.SecurityContext)
	}
	if got := bk.Resources.Limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse("2048Mi")) != 0 {
		t.Errorf("BuildKit memory limit %s", got.String())
	}
	argStr := fmt.Sprint(bk.Args)
	for _, want := range []string{pods.BuildKitAddr, pods.BuildKitRoot, "--oci-worker-no-process-sandbox"} {
		if !strings.Contains(argStr, want) {
			t.Errorf("sidecar args %v lack %s", bk.Args, want)
		}
	}
	c := pod.Spec.Containers[0]
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["PLOYD_IMAGE_REF"] != s.ServerImage.Ref || env["PLOYD_BUILDKIT_ADDR"] != pods.BuildKitAddr ||
		env["PLOYD_REGISTRY_INSECURE"] != "true" || env["PLOYD_DOCKER_CONFIG"] != pods.DockerConfigDir {
		t.Fatalf("agent env %v", env)
	}
	if got := c.Resources.Limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse("512Mi")) != 0 {
		t.Errorf("agent memory %s", got.String())
	}
	if *c.SecurityContext.ReadOnlyRootFilesystem != true || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Error("the agent container lost its restricted context")
	}
	mounts := map[string]string{}
	for _, m := range c.VolumeMounts {
		mounts[m.Name] = m.MountPath
	}
	if mounts["buildkit-run"] != pods.BuildKitSocketDir || mounts["registry-auth"] != pods.DockerConfigDir {
		t.Fatalf("agent mounts %v", mounts)
	}
	raw := fmt.Sprintf("%+v", pod.Spec)
	if strings.Contains(raw, "secret-value") || string(sec.Data["env.VITE_KEY"]) != "secret-value" {
		t.Fatal("build-time value must be in the Secret only")
	}

	spa, _, err := k.Objects(spec(), "")
	if err != nil || len(spa.Spec.InitContainers) != 1 || spa.Spec.InitContainers[0].Name != pods.HelperContainer {
		t.Fatalf("SPA pod init containers: %+v %v", spa.Spec.InitContainers, err)
	}
	s.ServerImage = &pods.ServerImage{}
	if _, _, err := k.Objects(s, ""); err == nil {
		t.Error("a server build without an image reference")
	}
}

func TestStateOfReadsResult(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
		Name: pods.ContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			Message: `{"imageDigest":"sha256:ab"}` + "\n"}}}}}}
	if st := pods.StateOf(pod); st.Phase != pods.Succeeded || st.Result != `{"imageDigest":"sha256:ab"}` {
		t.Fatalf("%+v", st)
	}
}

func TestPendingStateSaysWhy(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		Message: "0/1 nodes are available: 1 Insufficient memory."}}}}
	st := pods.StateOf(pod)
	if st.Phase != pods.Pending || !strings.Contains(st.Message, "Unschedulable") || !strings.Contains(st.Message, "Insufficient memory") {
		t.Fatalf("state %+v", st)
	}
}
