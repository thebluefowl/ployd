// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

// The CRDs' validation (OpenAPI patterns, enums and CEL rules) checked by a
// real kube-apiserver. Run with `make test-envtest`, which fetches the
// envtest binaries and sets KUBEBUILDER_ASSETS.
package v1alpha1_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/fakes/k8s"
)

const ns = "ployd-t-acme"

var k8sClient client.Client

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Fprintln(os.Stderr, "envtest: KUBEBUILDER_ASSETS is not set; skipping. Run `make test-envtest`.")
		os.Exit(0)
	}
	_, file, _, _ := runtime.Caller(0)
	te := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(filepath.Dir(file), "..", "..", "charts", "ployd", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := te.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "envtest: start:", err)
		os.Exit(1)
	}
	code := func() int {
		k8sClient, err = client.New(cfg, client.Options{Scheme: k8s.Scheme()})
		if err != nil {
			fmt.Fprintln(os.Stderr, "envtest: client:", err)
			return 1
		}
		if err := k8sClient.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			fmt.Fprintln(os.Stderr, "envtest: namespace:", err)
			return 1
		}
		return m.Run()
	}()
	if err := te.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, "envtest: stop:", err)
	}
	os.Exit(code)
}

var seq int

func meta(prefix string) metav1.ObjectMeta {
	seq++
	return metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("%s-%d", prefix, seq)}
}

const digest = "registry.example.com/acme/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func spaRelease() *v1alpha1.Release {
	return &v1alpha1.Release{
		ObjectMeta: meta("rel"),
		Spec: v1alpha1.ReleaseSpec{
			ID: "rel_1", ProjectRef: v1alpha1.ObjectRef{Name: "web"}, EnvironmentRef: v1alpha1.ObjectRef{Name: "web-production"},
			BuildID: "bld_1", CommitSHA: "abc123", Source: v1alpha1.SourceDeploy,
			Workload:        v1alpha1.Workload{Type: v1alpha1.WorkloadSPA, SPA: &v1alpha1.SPAWorkload{ManifestKey: "manifests/rel_1.json"}},
			ResolvedConfig:  &k8sruntime.RawExtension{Raw: []byte(`{"framework":"vite","build":{"command":"pnpm build"}}`)},
			EnvSnapshotHash: "h1",
		},
	}
}

func nodeRelease() *v1alpha1.Release {
	r := spaRelease()
	r.Spec.Workload = v1alpha1.Workload{Type: v1alpha1.WorkloadNodeServer, NodeServer: &v1alpha1.NodeServerWorkload{
		Image: digest, Port: 3000, HealthPath: "/healthz",
		StaticMounts: []v1alpha1.StaticMount{{PathPrefix: "/_next/static", ManifestKey: "manifests/rel_1-static.json"}},
	}}
	return r
}

func environment(hosts ...string) *v1alpha1.Environment {
	return &v1alpha1.Environment{
		ObjectMeta: meta("env"),
		Spec: v1alpha1.EnvironmentSpec{
			ID: "env_1", ProjectRef: v1alpha1.ObjectRef{Name: "web"}, Kind: v1alpha1.EnvironmentProduction,
			Ref: v1alpha1.GitRef{Branch: "main"}, Hostnames: hosts,
		},
	}
}

func domain(host string) *v1alpha1.Domain {
	return &v1alpha1.Domain{
		ObjectMeta: meta("dom"),
		Spec: v1alpha1.DomainSpec{
			ID: "dom_1", ProjectRef: v1alpha1.ObjectRef{Name: "web"}, EnvironmentRef: v1alpha1.ObjectRef{Name: "web-production"},
			Hostname: host, OwnershipToken: "tok",
		},
	}
}

func cronJob(schedule string) *v1alpha1.Job {
	return &v1alpha1.Job{
		ObjectMeta: meta("job"),
		Spec: v1alpha1.JobSpec{
			ID: "job_1", ProjectRef: v1alpha1.ObjectRef{Name: "web"}, Type: v1alpha1.JobHTTP,
			Schedule: schedule, HTTP: &v1alpha1.HTTPJob{Path: "/api/cron"},
		},
	}
}

func config(name, mainDomain string) *v1alpha1.PloydConfig {
	return &v1alpha1.PloydConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.PloydConfigSpec{PlatformAdmins: []string{"admin@example.com"}, MainDomain: mainDomain, PreviewDomain: "preview.example.com"},
	}
}

func project() *v1alpha1.Project {
	return &v1alpha1.Project{
		ObjectMeta: meta("prj"),
		Spec: v1alpha1.ProjectSpec{
			ID: "prj_1", TeamID: "team_1", DisplayName: "Web",
			Repo:             v1alpha1.RepoRef{Owner: "acme", Name: "web", InstallationID: 42},
			ProductionBranch: "main", Preview: v1alpha1.PreviewPolicy{Mode: v1alpha1.PreviewPR},
		},
	}
}

func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := k8sClient.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

// mustReject asserts err is an Invalid error whose message contains want.
func mustReject(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: accepted, want rejected", what)
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("%s: err = %v, want Invalid", what, err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: err = %v, want it to mention %q", what, err, want)
	}
}

func TestValidObjectsAccepted(t *testing.T) {
	for _, obj := range []client.Object{
		project(),
		environment("web-acme.ployd.example.com", "www.acme.com"),
		spaRelease(),
		nodeRelease(),
		domain("www.acme.com"),
		cronJob("*/5 * * * *"),
		&v1alpha1.Job{ObjectMeta: meta("job"), Spec: v1alpha1.JobSpec{
			ID: "job_2", ProjectRef: v1alpha1.ObjectRef{Name: "web"}, Type: v1alpha1.JobCommand,
			Command: &v1alpha1.CommandJob{Command: []string{"node", "scripts/migrate.js"}},
		}},
		config("ployd", "ployd.example.com"),
	} {
		mustCreate(t, obj)
	}
}

func TestReleaseSpecUpdateRejected(t *testing.T) {
	ctx := context.Background()
	for name, mutate := range map[string]func(*v1alpha1.Release){
		"commit":   func(r *v1alpha1.Release) { r.Spec.CommitSHA = "def456" },
		"workload": func(r *v1alpha1.Release) { r.Spec.Workload.SPA.ManifestKey = "manifests/other.json" },
		"envHash":  func(r *v1alpha1.Release) { r.Spec.EnvSnapshotHash = "h2" },
		"config": func(r *v1alpha1.Release) {
			r.Spec.ResolvedConfig = &k8sruntime.RawExtension{Raw: []byte(`{"framework":"next"}`)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := spaRelease()
			mustCreate(t, r)
			mutate(r)
			mustReject(t, "update "+name, k8sClient.Update(ctx, r), "Release spec is immutable")
		})
	}

	// Labels (pinning) and status are still writable.
	r := spaRelease()
	mustCreate(t, r)
	r.Labels = map[string]string{v1alpha1.LabelPinned: "true"}
	if err := k8sClient.Update(ctx, r); err != nil {
		t.Fatalf("pin label: %v", err)
	}
	r.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Valid",
		LastTransitionTime: metav1.Now(),
	}}
	if err := k8sClient.Status().Update(ctx, r); err != nil {
		t.Fatalf("status update: %v", err)
	}
}

func TestUnknownWorkloadTypeRejected(t *testing.T) {
	ctx := context.Background()
	for _, typ := range []v1alpha1.WorkloadType{"manifests", "SPA", ""} {
		r := spaRelease()
		r.Spec.Workload.Type = typ
		mustReject(t, "type "+string(typ), k8sClient.Create(ctx, r), "spec.workload.type")
	}

	// The member must match the discriminator.
	r := spaRelease()
	r.Spec.Workload.Type = v1alpha1.WorkloadNodeServer
	mustReject(t, "node-server without nodeServer", k8sClient.Create(ctx, r), "nodeServer is required")

	r = nodeRelease()
	r.Spec.Workload.SPA = &v1alpha1.SPAWorkload{ManifestKey: "manifests/x.json"}
	mustReject(t, "node-server with spa", k8sClient.Create(ctx, r), "spa is required when type is spa and forbidden otherwise")

	r = nodeRelease()
	r.Spec.Workload.NodeServer.Image = "registry.example.com/acme/web:latest"
	mustReject(t, "image by tag", k8sClient.Create(ctx, r), "spec.workload.nodeServer.image")

	r = nodeRelease()
	r.Spec.Workload.Type = v1alpha1.WorkloadWorker
	mustReject(t, "worker without worker", k8sClient.Create(ctx, r), "worker is required")
	r = nodeRelease()
	r.Spec.Workload.Type = v1alpha1.WorkloadImage
	mustReject(t, "image without image", k8sClient.Create(ctx, r), "image is required")
	for _, typ := range []v1alpha1.WorkloadType{v1alpha1.WorkloadManifests, v1alpha1.WorkloadHelm} {
		r = nodeRelease()
		r.Spec.Workload.Type = typ
		mustReject(t, string(typ)+" without its member", k8sClient.Create(ctx, r), string(typ)+" is required")
	}
	r = spaRelease()
	r.Spec.Workload = v1alpha1.Workload{Type: v1alpha1.WorkloadManifests, Manifests: &v1alpha1.BundleWorkload{
		BundleKey: "bundles/not-a-digest.yaml", Digest: "sha256:" + strings.Repeat("0", 64)}}
	mustReject(t, "bundle key", k8sClient.Create(ctx, r), "spec.workload.manifests.bundleKey")
	r = nodeRelease()
	r.Spec.Workload.Type = v1alpha1.WorkloadStateful
	mustReject(t, "stateful without stateful", k8sClient.Create(ctx, r), "stateful is required")
	r = nodeRelease()
	r.Spec.Workload.Sidecars = []v1alpha1.Sidecar{{Name: "proxy", Image: "registry.example.com/acme/proxy:2"}}
	mustReject(t, "sidecar by tag", k8sClient.Create(ctx, r), "sidecars[0].image")
	r = spaRelease()
	r.Spec.Workload.Sidecars = []v1alpha1.Sidecar{{Name: "proxy", Image: "registry.example.com/acme/proxy@sha256:" + strings.Repeat("a", 64)}}
	mustReject(t, "sidecar on a spa", k8sClient.Create(ctx, r), "sidecars are forbidden for spa")
}

func TestBadHostnameRejected(t *testing.T) {
	ctx := context.Background()
	bad := []string{"WWW.acme.com", "www_acme.com", "-www.acme.com", "www-.acme.com", "www..acme.com", "acme.com.", "*.acme.com", "acme", "www.acme.com/x", strings.Repeat("a", 64) + ".com"}
	for _, h := range bad {
		mustReject(t, "domain "+h, k8sClient.Create(ctx, domain(h)), "spec.hostname")
	}
	for _, h := range []string{"WEB.example.com", "web_1.example.com", ""} {
		mustReject(t, "environment "+h, k8sClient.Create(ctx, environment("ok.example.com", h)), "spec.hostnames")
	}
	mustReject(t, "config mainDomain", k8sClient.Create(ctx, config("ployd", "Ployd.Example.com")), "spec.mainDomain")

	for _, h := range []string{"a.co", "xn--bcher-kva.example", "a-b.c-d.example.com", strings.Repeat("a", 63) + ".com"} {
		mustCreate(t, domain(h))
	}
}

func TestCronSchedule(t *testing.T) {
	ctx := context.Background()
	good := []string{
		"* * * * *", "*/5 * * * *", "0 0 1 1 *", "0 9 * * mon-fri", "15,45 8-18/2 1-15 JAN,jul ?",
		"59 23 31 12 7", "0 0 * * SUN", "5-10/3 * * * *", "0\t0 * * *",
		"@hourly", "@daily", "@midnight", "@weekly", "@monthly", "@yearly", "@annually",
	}
	for _, s := range good {
		mustCreate(t, cronJob(s))
	}
	bad := []string{
		"* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 13 *",
		"* * * * 8", "@every 1h", "@reboot", " * * * * *", "*/0 * * * *", "a b c d e",
		"TZ=UTC * * * * *", "* * * foo *", "1,,2 * * * *", "1- * * * *", "? * * * *",
	}
	for _, s := range bad {
		mustReject(t, fmt.Sprintf("schedule %q", s), k8sClient.Create(ctx, cronJob(s)), "spec.schedule")
	}
}

func TestJobTypeDiscriminator(t *testing.T) {
	ctx := context.Background()
	j := cronJob("@daily")
	j.Spec.HTTP = nil
	mustReject(t, "http without http", k8sClient.Create(ctx, j), "http is required")

	j = cronJob("@daily")
	j.Spec.Command = &v1alpha1.CommandJob{Command: []string{"true"}}
	mustReject(t, "http with command", k8sClient.Create(ctx, j), "command is required when type is command")
}

func TestPloydConfigRules(t *testing.T) {
	ctx := context.Background()
	mustReject(t, "other name", k8sClient.Create(ctx, config("other", "")), "must be named ployd")
	c := config("ployd", "")
	c.Name = "ployd"
	c.Spec.PlatformAdmins = nil
	mustReject(t, "no admins", k8sClient.Create(ctx, c), "spec.platformAdmins")
	c = config("ployd", "")
	c.Spec.MaxPreviews = -1
	mustReject(t, "negative maxPreviews", k8sClient.Create(ctx, c), "spec.maxPreviews")
}

// WP-32: PloydConfig spec.backup is optional; when set, the schedule is a
// six-field cron, the retention CloudNativePG's form and the path s3://.
func TestPloydConfigBackup(t *testing.T) {
	ctx := context.Background()
	bad := []struct {
		what, want string
		b          v1alpha1.BackupSpec
	}{
		{"five-field schedule", "spec.backup.schedule", v1alpha1.BackupSpec{Enabled: true, Schedule: "0 3 * * *"}},
		{"retention in hours", "spec.backup.retention", v1alpha1.BackupSpec{Enabled: true, Retention: "12h"}},
		{"path without s3://", "spec.backup.objectStore.path", v1alpha1.BackupSpec{Enabled: true, ObjectStore: v1alpha1.BackupObjectStore{Path: "ployd/backups"}}},
	}
	for _, tc := range bad {
		c := config("ployd", "")
		c.Spec.Backup = &tc.b
		mustReject(t, tc.what, k8sClient.Create(ctx, c), tc.want)
	}

	// TestValidObjectsAccepted may have created the one PloydConfig: update
	// it, or create it.
	c := &v1alpha1.PloydConfig{}
	backup := &v1alpha1.BackupSpec{Enabled: true, ObjectStore: v1alpha1.BackupObjectStore{Path: "s3://ployd/backups/postgres"}}
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: "ployd"}, c); err == nil {
		c.Spec.Backup = backup
		if err := k8sClient.Update(ctx, c); err != nil {
			t.Fatal(err)
		}
	} else {
		c = config("ployd", "")
		c.Spec.Backup = backup
		mustCreate(t, c)
	}
	got := &v1alpha1.PloydConfig{}
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: "ployd"}, got); err != nil {
		t.Fatal(err)
	}
	if b := got.Spec.Backup; b == nil || b.Schedule != "0 0 3 * * *" || b.Retention != "30d" {
		t.Fatalf("defaults not applied: %+v", b)
	}
}
