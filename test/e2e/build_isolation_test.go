// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

// WP-05 isolation acceptance on a real cluster: build pods made by the
// builder's own code (pods.Kube) cannot reach the metadata address, the
// Kubernetes API or other cluster services; cannot read another project's
// cache; fail alone when over their memory limit; and keep build-time
// secrets out of their logs. Each test skips when the cluster lacks what it
// needs (the builds namespace, the builder image, the NetworkPolicy).
package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/thebluefowl/ployd/internal/build/pods"
	"github.com/thebluefowl/ployd/internal/db"
)

const biNamespace = "ployd-builds"

func biEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// biKube is the builder's real pod runner against the e2e cluster.
func biKube(t *testing.T, cache string) *pods.Kube {
	t.Helper()
	rc, err := config.GetConfig()
	if err != nil {
		t.Skipf("no kubeconfig: %v", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(rc, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	// The chart creates the builds namespace and the build-pod
	// NetworkPolicy these tests check.
	installChart(t)
	var ns corev1.Namespace
	if err := c.Get(context.Background(), client.ObjectKey{Name: biNamespace}, &ns); err != nil {
		t.Fatalf("namespace %s: %v", biNamespace, err)
	}
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		t.Fatal(err)
	}
	return &pods.Kube{Client: c, LogClient: cs.CoreV1(), Config: pods.Config{Namespace: biNamespace, CacheType: cache,
		ImagePullPolicy: corev1.PullNever}}
}

func biImage() string {
	return biEnv("PLOYD_IMAGE_REPO", "ployd.local") + "/ployd-builder:" + biEnv("PLOYD_IMAGE_TAG", "e2e")
}

func biSpec(project string, mem int, command string) pods.Spec {
	return pods.Spec{
		BuildID: db.NewID(db.PrefixBuild), ReleaseID: db.NewID(db.PrefixRelease), TeamID: "team_e2e",
		ProjectID: project, Attempt: 1, Image: biImage(), Plan: "{}", SourceURL: "file:///dev/null",
		Token: "ghs_e2e-token-value", S3: pods.S3{Endpoint: biEnv("PLOYD_E2E_S3_ENDPOINT", "http://seaweedfs.seaweedfs:8333"),
			Bucket: biEnv("PLOYD_E2E_S3_BUCKET", "ployd"), Region: "us-east-1"},
		CPU: "100m", MemoryMiB: mem, Timeout: 5 * time.Minute, Command: []string{"sh", "-c", command},
	}
}

// biRun starts the pod and waits for it to finish, returning its state
// and log. It skips when the builder image is not on the node.
func biRun(t *testing.T, k *pods.Kube, s pods.Spec) (pods.State, string) {
	t.Helper()
	return biWait(t, k, biStart(t, k, s), s.Image)
}

func biStart(t *testing.T, k *pods.Kube, s pods.Spec) string {
	t.Helper()
	t.Cleanup(func() { _ = k.Delete(context.Background(), s.BuildID) })
	name, err := k.Start(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func biWait(t *testing.T, k *pods.Kube, name, image string) (pods.State, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for {
		st, err := k.State(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if st.Phase == pods.Succeeded || st.Phase == pods.Failed || st.Phase == pods.Lost {
			return st, biLogs(t, k, name)
		}
		var pod corev1.Pod
		if k.Client.Get(ctx, client.ObjectKey{Namespace: biNamespace, Name: name}, &pod) == nil {
			for _, cs := range pod.Status.ContainerStatuses {
				if w := cs.State.Waiting; w != nil && (w.Reason == "ErrImageNeverPull" || w.Reason == "ImagePullBackOff" || w.Reason == "ErrImagePull") {
					t.Skipf("builder image %s is not loaded: %s", image, w.Reason)
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("pod %s did not finish", name)
		case <-time.After(time.Second):
		}
	}
}

func biLogs(t *testing.T, k *pods.Kube, name string) string {
	t.Helper()
	rc, err := k.Logs(context.Background(), name, false)
	if err != nil {
		return ""
	}
	defer func() { _ = rc.Close() }()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func biKubectl(t *testing.T, args ...string) (string, error) {
	t.Helper()
	// stdout only: kubectl prints deprecation warnings on stderr.
	var stderr strings.Builder
	cmd := exec.Command("kubectl", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return strings.TrimSpace(string(out) + stderr.String()), err
	}
	return strings.TrimSpace(string(out)), nil
}

// A build cannot reach the metadata address, the Kubernetes API or any
// cluster service; DNS and the object store still work (or the policy
// would only be proving that everything is broken).
func TestBuildPodNetworkIsolation(t *testing.T) {
	k := biKube(t, pods.CacheEmptyDir)
	if _, err := biKubectl(t, "-n", biNamespace, "get", "networkpolicy", "ployd-build-pods"); err != nil {
		t.Skip("NetworkPolicy ployd-build-pods is not installed")
	}
	apiIP, _ := biKubectl(t, "-n", "default", "get", "endpointslices", "-l", "kubernetes.io/service-name=kubernetes",
		"-o", "jsonpath={.items[0].endpoints[0].addresses[0]}")
	apiPort, _ := biKubectl(t, "-n", "default", "get", "endpointslices", "-l", "kubernetes.io/service-name=kubernetes",
		"-o", "jsonpath={.items[0].ports[0].port}")
	if apiIP == "" || apiPort == "" {
		t.Fatalf("no endpoint for the kubernetes Service: %q:%q", apiIP, apiPort)
	}
	blocked := []string{"169.254.169.254:80", "kubernetes.default.svc.cluster.local:443", apiIP + ":" + apiPort}
	if _, err := biKubectl(t, "-n", "ployd-system", "get", "service", "ployd-api"); err == nil {
		blocked = append(blocked, "ployd-api.ployd-system.svc.cluster.local:80")
	}
	allowed := []string{"kube-dns.kube-system.svc.cluster.local:53", "seaweedfs.seaweedfs.svc.cluster.local:8333"}
	probe := `const net = require("node:net");
const try1 = (hp) => new Promise((res) => {
  const i = hp.lastIndexOf(":"); const s = net.connect({host: hp.slice(0, i), port: +hp.slice(i + 1), timeout: 4000});
  s.on("connect", () => { s.destroy(); res("open"); });
  s.on("timeout", () => { s.destroy(); res("closed:timeout"); });
  s.on("error", (e) => res("closed:" + e.code));
});
(async () => { for (const hp of process.argv.slice(1)) console.log("PROBE " + hp + " " + await try1(hp)); })();`
	args := append(append([]string{}, blocked...), allowed...)
	// kind's kindnet enforces NetworkPolicy (kube-network-policies) from an
	// informer: a new pod's address is added to its rules a moment after
	// the pod starts, so the probe waits for that first. A CNI that
	// programs policy before the container starts (Calico, Cilium) has no
	// such window; production clusters should use one.
	cmd := "sleep 10; node -e '" + strings.ReplaceAll(probe, "'", `'\''`) + "' " + strings.Join(args, " ")
	st, out := biRun(t, k, biSpec("prj_e2enet0000000000000000000", 256, cmd))
	if st.Phase != pods.Succeeded {
		t.Fatalf("probe pod: %+v\n%s", st, out)
	}
	result := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "PROBE" {
			result[f[1]] = f[2]
		}
	}
	for _, hp := range blocked {
		if result[hp] == "open" || result[hp] == "" {
			t.Errorf("build pod reached %s (%q)", hp, result[hp])
		}
	}
	for _, hp := range allowed {
		if result[hp] != "open" {
			t.Errorf("build pod cannot reach %s (%q): the policy blocks too much", hp, result[hp])
		}
	}
	t.Logf("probes: %v", result)
	if t.Failed() {
		// Which CNI enforces (or not) the policy.
		ds, _ := biKubectl(t, "-n", "kube-system", "get", "ds", "-o", "wide")
		logs, _ := biKubectl(t, "-n", "kube-system", "logs", "ds/kindnet", "--tail=60")
		t.Logf("kube-system DaemonSets:\n%s\nkindnet log:\n%s", ds, logs)
	}
}

// A build cannot read another project's cache: project B's pod sees none of
// what project A's pod wrote to its /cache, and has no way to the node's
// cache directory.
func TestBuildCacheIsolation(t *testing.T) {
	k := biKube(t, biEnv("PLOYD_E2E_CACHE_TYPE", pods.CachePVC))
	a := biSpec("prj_e2ecachea00000000000000000", 128, "echo project-a-private > /cache/secret.txt && ls -la /cache")
	st, out := biRun(t, k, a)
	if st.Phase != pods.Succeeded {
		t.Fatalf("project A pod: %+v\n%s", st, out)
	}
	b := biSpec("prj_e2ecacheb00000000000000000", 128,
		"ls -la /cache; cat /cache/secret.txt 2>&1; ls /var/lib/ployd/cache 2>&1; echo done")
	st, out = biRun(t, k, b)
	if st.Phase != pods.Succeeded {
		t.Fatalf("project B pod: %+v\n%s", st, out)
	}
	if strings.Contains(out, "project-a-private") {
		t.Fatalf("project B read project A's cache:\n%s", out)
	}
	// A's own next build does see it (the cache works).
	again := biSpec(a.ProjectID, 128, "cat /cache/secret.txt")
	if st, out := biRun(t, k, again); k.Config.CacheType == pods.CachePVC && (st.Phase != pods.Succeeded || !strings.Contains(out, "project-a-private")) {
		t.Errorf("project A's cache not kept: %+v\n%s", st, out)
	}
}

// A build over its memory limit fails alone (out of memory); a build
// running next to it finishes.
func TestBuildMemoryLimitIsolation(t *testing.T) {
	k := biKube(t, pods.CacheEmptyDir)
	hog := biSpec("prj_e2ememhog0000000000000000", 128,
		`node -e 'const a = []; for (;;) { a.push(Buffer.alloc(16 << 20, 1)); }'`)
	calm := biSpec("prj_e2ememok00000000000000000", 256, `sleep 15; echo calm-finished`)
	hogPod, calmPod := biStart(t, k, hog), biStart(t, k, calm)
	st, out := biWait(t, k, hogPod, hog.Image)
	if st.Phase != pods.Failed || (st.Reason != pods.ReasonOutOfMemory && st.Reason != pods.ReasonError) {
		t.Fatalf("memory hog: %+v\n%s", st, out)
	}
	if st.Reason != pods.ReasonOutOfMemory {
		t.Logf("hog failed with %s (node's own heap limit hit before the cgroup's): %s", st.Reason, st.Message)
	}
	cst, cout := biWait(t, k, calmPod, calm.Image)
	if cst.Phase != pods.Succeeded || !strings.Contains(cout, "calm-finished") {
		t.Fatalf("neighbour build: %+v\n%s", cst, cout)
	}
}

// Build-time secrets reach the build as env vars but appear in no build
// log and nowhere in the pod object; the real driver runs the build.
func TestBuildSecretsNotInLogs(t *testing.T) {
	k := biKube(t, pods.CacheEmptyDir)
	const secret = "e2e-very-secret-build-value"
	tgz := biTarGz(t, map[string]string{"index.html": "<h1>e2e</h1>"})
	plan, _ := json.Marshal(map[string]any{"root": ".", "framework": "static", "workload": "spa", "packageManager": "none",
		"installDir": ".", "build": `echo "secret=$E2E_SECRET"; echo "token=$(cat /var/run/ployd/source/token)"; mkdir -p out; cp index.html out/`,
		"output": "out", "node": "24", "sync": map[string]any{}})
	// The helper container fetches the source, so the tarball goes on the
	// workspace volume both containers mount, and the URL is the spec's.
	srcPath := pods.WorkspaceDir + "/src.tgz"
	s := biSpec("prj_e2esecret000000000000000", 256, fmt.Sprintf(
		"echo %s | base64 -d > %s && exec %s",
		base64.StdEncoding.EncodeToString(tgz), srcPath, pods.AgentPath))
	s.SourceURL = "file://" + srcPath
	s.Plan = string(plan)
	s.BuildEnv = map[string]string{"E2E_SECRET": secret}
	st, out := biRun(t, k, s)
	if strings.Contains(out, secret) || strings.Contains(out, s.Token) {
		t.Fatalf("secret in the build log:\n%s", out)
	}
	if !strings.Contains(out, "secret=********") {
		t.Fatalf("the build did not run with the secret (state %+v):\n%s", st, out)
	}
	podJSON, _ := biKubectl(t, "-n", biNamespace, "get", "pods", "-l", pods.LabelBuild+"="+s.BuildID, "-o", "json")
	if strings.Contains(podJSON, secret) {
		t.Fatal("secret in the pod object")
	}
	// ployd-sync needs the bucket; the log check above is the point here.
	t.Logf("driver ended %+v", st)
}

func biTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "repo-sha/", Typeflag: tar.TypeDir, Mode: 0o755})
	for n, c := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "repo-sha/" + n, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(c))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(c))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}
