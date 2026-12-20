// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

// The operator against a real kube-apiserver (envtest) and a real Postgres.
// Run with `make test-operator`: it needs KUBEBUILDER_ASSETS (setup-envtest)
// and PLOYD_TEST_DATABASE_URL. The Ployd CRDs come from charts/ployd/crds;
// the Gateway API (v1.6.1, what Envoy Gateway v1.10 bundles) and
// cert-manager (v1.21.3) CRDs are vendored in testdata/crds.
package operator_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/internal/operator"
	"github.com/thebluefowl/ployd/internal/operator/workload"
	"github.com/thebluefowl/ployd/migrations"
)

const (
	systemNS   = "ployd-system"
	mainDomain = "apps.example.test"
)

var (
	k8sClient client.Client
	store     *db.Store
)

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" || os.Getenv(dbtest.EnvVar) == "" {
		fmt.Fprintln(os.Stderr, "operator envtest: KUBEBUILDER_ASSETS or PLOYD_TEST_DATABASE_URL is not set; skipping. Run `make test-operator`.")
		os.Exit(0)
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dsn, drop, err := newDatabase(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "database:", err)
		return 1
	}
	defer drop()
	if err := migrations.Up(ctx, dsn); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		return 1
	}
	keys, err := envelope.NewStaticKeys("k1", map[string][]byte{"k1": make([]byte, envelope.KeySize)})
	if err != nil {
		fmt.Fprintln(os.Stderr, "keys:", err)
		return 1
	}
	if store, err = db.Open(ctx, dsn, envelope.NewLocal(keys)); err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		return 1
	}
	defer store.Close()

	_, file, _, _ := runtime.Caller(0)
	here := filepath.Dir(file)
	te := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(here, "..", "..", "charts", "ployd", "crds"), filepath.Join(here, "testdata", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := te.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "envtest: start:", err)
		return 1
	}
	defer func() { _ = te.Stop() }()

	ctrl.SetLogger(zap.New(zap.WriteTo(os.Stderr)))
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 operator.Scheme(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "manager:", err)
		return 1
	}
	k8sClient = mgr.GetClient()
	direct, err := client.New(cfg, client.Options{Scheme: operator.Scheme()})
	if err != nil {
		fmt.Fprintln(os.Stderr, "client:", err)
		return 1
	}
	if err := direct.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: systemNS}}); err != nil {
		fmt.Fprintln(os.Stderr, "namespace:", err)
		return 1
	}
	err = operator.Setup(mgr, &operator.Store{DB: store}, operator.Config{
		Gateway: operator.GatewayConfig{Enabled: true, Namespace: systemNS, ClassName: "ployd",
			IssuerKind: "ClusterIssuer", Issuer: "ployd-dev-ca", EdgeService: "ployd-edge", EdgePort: 80,
			DomainIssuer: "ployd-http01", DomainIssuerKind: "ClusterIssuer"},
		OutboxPoll: 200 * time.Millisecond, Resync: -1,
		PreDeploy:   operator.PreDeployConfig{PodLogs: preLogs, Logs: preStore}, // predeploy_envtest_test.go
		CommandJobs: operator.CommandJobConfig{PodLogs: preLogs},                // commandjob_envtest_test.go
		Workloads: operator.WorkloadConfig{MinReplicas: 2, MaxReplicas: 4, RolloutTimeout: 2 * time.Minute,
			NodeServer: workload.NodeServer{SQLite: workload.SQLiteConfig{LitestreamImage: "litestream/litestream:0.3.13",
				GuardImage: "ployd-operator:test", ClusterRole: "ployd-sqlite", Endpoint: "http://s3.test:8333", Bucket: "ployd",
				Region: "us-east-1", AccessKey: "ak", SecretKey: "sk"}},
			Network:  &workload.NetworkRules{IngressNamespaces: []string{"envoy-gateway-system", systemNS}},
			Inflight: &fakeInflight},
		DBCheck:    operator.DBCheckConfig{Image: dbCheckImage},    // extdb_envtest_test.go
		AlertRules: operator.AlertRulesConfig{Namespace: systemNS}, // alertrules_envtest_test.go
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "setup:", err)
		return 1
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		fmt.Fprintln(os.Stderr, "cache did not sync")
		return 1
	}
	if err := direct.Create(ctx, &v1alpha1.PloydConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "ployd"},
		Spec:       v1alpha1.PloydConfigSpec{PlatformAdmins: []string{"admin@example.test"}, MainDomain: mainDomain},
	}); err != nil {
		fmt.Fprintln(os.Stderr, "ploydconfig:", err)
		return 1
	}
	k8sClient = direct // read straight from the API server in assertions
	code := m.Run()
	cancel()
	if err := <-done; err != nil {
		fmt.Fprintln(os.Stderr, "manager:", err)
	}
	return code
}

// newDatabase is dbtest.NewDatabase for TestMain (no testing.T there).
func newDatabase(ctx context.Context) (string, func(), error) {
	base := os.Getenv(dbtest.EnvVar)
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = admin.Close(ctx) }()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "ployd_operator_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		return "", nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", nil, err
	}
	u.Path = "/" + name
	return u.String(), func() {
		c, err := pgx.Connect(context.Background(), base)
		if err != nil {
			return
		}
		defer func() { _ = c.Close(context.Background()) }()
		_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	}, nil
}

// eventually retries f until it returns nil or 30 s pass.
func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type seeded struct {
	team db.Team
	prj  db.Project
	env  db.Environment
}

func (s seeded) ns() string { return s.team.Namespace }

// seedProject writes what ployd-api writes when a project is created: the
// team, the project, its production environment and their outbox rows.
func seedProject(t *testing.T, slug string) seeded {
	t.Helper()
	ctx := context.Background()
	var s seeded
	err := store.WithTx(ctx, func(r *db.Repos) error {
		var err error
		if s.team, err = r.Teams.Create(ctx, db.Team{Slug: slug, Name: slug}); err != nil {
			return err
		}
		if s.prj, err = r.Projects.Create(ctx, db.NewProject(s.team.ID, slug, slug, "acme", slug, 42, "main")); err != nil {
			return err
		}
		if s.env, err = r.Environments.Create(ctx, db.Environment{ProjectID: s.prj.ID, Kind: "production",
			Hostname: slug + "." + mainDomain}); err != nil {
			return err
		}
		if _, err = r.Outbox.Enqueue(ctx, "project", s.prj.ID); err != nil {
			return err
		}
		_, err = r.Outbox.Enqueue(ctx, "environment", s.env.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// seedSucceededBuild writes what ployd-build writes in one transaction when
// a build succeeds: the build row, a release (source=deploy), the
// environment's new current release, the outbox rows and build.succeeded.
func seedSucceededBuild(t *testing.T, s seeded, pinned bool) db.Release {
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
		hash := "abc"
		rel, err = r.Releases.Create(ctx, db.Release{EnvironmentID: s.env.ID, BuildID: &b.ID, Source: "deploy",
			Workload: "spa", ResolvedConfig: map[string]any{"build": map[string]any{"output": "dist"}},
			EnvSnapshotHash: &hash, Pinned: pinned})
		if err != nil {
			return err
		}
		if err := r.Environments.SetCurrentRelease(ctx, s.env.ID, rel.ID); err != nil {
			return err
		}
		if _, err := r.Outbox.Enqueue(ctx, "release", rel.ID); err != nil {
			return err
		}
		if _, err := r.Outbox.Enqueue(ctx, "environment", s.env.ID); err != nil {
			return err
		}
		_, err = r.Events.Insert(ctx, db.Event{Type: "build.succeeded", TeamID: s.team.ID, ProjectID: &s.prj.ID,
			Actor: db.EventActor{Type: "system"}, Data: map[string]any{"buildId": b.ID, "commitSha": sha, "durationMs": 1}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func getEnv(s seeded) (*v1alpha1.Environment, error) {
	var env v1alpha1.Environment
	err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: s.ns(), Name: operator.CRName(s.env.ID)}, &env)
	return &env, err
}

func serving(s seeded, rel db.Release) error {
	env, err := getEnv(s)
	if err != nil {
		return err
	}
	if env.Spec.ReleaseRef == nil || env.Spec.ReleaseRef.Name != operator.CRName(rel.ID) {
		return fmt.Errorf("releaseRef = %v", env.Spec.ReleaseRef)
	}
	if env.Status.CurrentRelease != operator.CRName(rel.ID) || env.Status.ManifestKey != "manifests/"+rel.ID+".json" ||
		env.Status.Phase != v1alpha1.PhaseRunning || !meta.IsStatusConditionTrue(env.Status.Conditions, v1alpha1.ConditionReady) {
		return fmt.Errorf("status = %+v", env.Status)
	}
	var deployed *string
	if err := store.Pool.QueryRow(context.Background(), `SELECT deployed_release_id FROM environments WHERE id = $1`,
		s.env.ID).Scan(&deployed); err != nil {
		return err
	}
	if deployed == nil || *deployed != rel.ID {
		return fmt.Errorf("deployed_release_id = %v", deployed)
	}
	return nil
}

func deployEvents(t *testing.T, envID string) []db.Event {
	t.Helper()
	rows, err := store.Pool.Query(context.Background(), `SELECT seq, id, type, occurred_at, team_id, project_id,
		environment_id, actor, trigger, data FROM events WHERE environment_id = $1 AND type = 'deploy.succeeded' ORDER BY seq`, envID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := pgx.CollectRows(rows, pgx.RowToStructByName[db.Event])
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// validateEvent checks e against contracts/events.schema.json.
func validateEvent(t *testing.T, e db.Event) {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	b, _ := contracts.FS.ReadFile(contracts.EventsSchema)
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddResource(contracts.EventsSchema, doc); err != nil {
		t.Fatal(err)
	}
	sch, err := c.Compile(contracts.EventsSchema)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{"id": e.ID, "type": e.Type, "occurredAt": e.OccurredAt.UTC().Format(time.RFC3339Nano),
		"teamId": e.TeamID, "projectId": *e.ProjectID, "environmentId": *e.EnvironmentID, "actor": e.Actor, "data": e.Data}
	raw, _ := json.Marshal(out)
	v, _ := jsonschema.UnmarshalJSON(strings.NewReader(string(raw)))
	if err := sch.Validate(v); err != nil {
		t.Fatalf("deploy.succeeded does not match the events schema: %v\n%s", err, raw)
	}
}

func getU(gvk schema.GroupVersionKind, ns, name string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u, k8sClient.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, u)
}

// WP-04 acceptance: a succeeded build row, picked up from the outbox,
// produces a Release and the Environment points at it. The operator writes
// deploy.succeeded once per pointer swap (ployd-api's edge server turns it
// into a RouteUpdate: that end-to-end half is w4stream's).
func TestSucceededBuildProducesReleaseAndEnvironmentServesIt(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "web")
	rel := seedSucceededBuild(t, s, false)

	eventually(t, "Release CR", func() error {
		var r v1alpha1.Release
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: operator.CRName(rel.ID)}, &r); err != nil {
			return err
		}
		if r.Spec.ID != rel.ID || r.Spec.Workload.SPA == nil || r.Spec.Workload.SPA.ManifestKey != "manifests/"+rel.ID+".json" ||
			r.Spec.BuildID != *rel.BuildID || r.Spec.Source != v1alpha1.SourceDeploy ||
			r.Labels[v1alpha1.LabelRelease] != rel.ID || r.Labels[v1alpha1.LabelTeam] != s.team.ID {
			return fmt.Errorf("release = %+v %v", r.Spec, r.Labels)
		}
		if !meta.IsStatusConditionTrue(r.Status.Conditions, v1alpha1.ConditionReady) {
			return fmt.Errorf("release not ready: %v", r.Status.Conditions)
		}
		return nil
	})
	eventually(t, "Environment serves the release", func() error { return serving(s, rel) })

	// The team namespace and the Project CR.
	var ns corev1.Namespace
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "ployd-t-web"}, &ns); err != nil {
		t.Fatal(err)
	}
	if ns.Labels[v1alpha1.LabelTeam] != s.team.ID || ns.Labels[v1alpha1.LabelManagedBy] != "ployd" {
		t.Fatalf("namespace labels = %v", ns.Labels)
	}
	var prj v1alpha1.Project
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: "web"}, &prj); err != nil {
		t.Fatal(err)
	}
	if prj.Spec.ID != s.prj.ID || prj.Spec.Repo.Name != "web" || prj.Labels[v1alpha1.LabelProject] != s.prj.ID {
		t.Fatalf("project = %+v", prj.Spec)
	}

	// Exactly one deploy.succeeded, matching the schema.
	eventually(t, "deploy.succeeded", func() error {
		if n := len(deployEvents(t, s.env.ID)); n != 1 {
			return fmt.Errorf("%d events", n)
		}
		return nil
	})
	ev := deployEvents(t, s.env.ID)[0]
	validateEvent(t, ev)
	if ev.Data["releaseId"] != rel.ID || ev.Data["url"] != "https://web."+mainDomain+"/" || ev.Data["source"] != "deploy" {
		t.Fatalf("event data = %v", ev.Data)
	}

	// The next build swaps the pointer: a second event, for the new release.
	rel2 := seedSucceededBuild(t, s, false)
	eventually(t, "Environment serves the second release", func() error { return serving(s, rel2) })
	eventually(t, "second deploy.succeeded", func() error {
		evs := deployEvents(t, s.env.ID)
		if len(evs) != 2 || evs[1].Data["releaseId"] != rel2.ID {
			return fmt.Errorf("%d events", len(evs))
		}
		return nil
	})
	// Reconciling again writes no more events.
	env, _ := getEnv(s)
	env.Annotations = map[string]string{"test/poke": "1"}
	if err := k8sClient.Update(ctx, env); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if n := len(deployEvents(t, s.env.ID)); n != 2 {
		t.Fatalf("%d deploy events after a no-op reconcile", n)
	}
	var pending int
	if err := store.Pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE processed_at IS NULL`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("%d outbox rows left unprocessed", pending)
	}
}

// WP-08: an SPA environment gets an HTTPRoute to ployd-edge (with the
// ReferenceGrant the cross-namespace backendRef needs), and the PloydConfig
// gets the shared Gateway, the HTTP redirect and the wildcard Certificate.
func TestGatewayCertificateAndHTTPRoute(t *testing.T) {
	s := seedProject(t, "shop")
	seedSucceededBuild(t, s, false)

	eventually(t, "HTTPRoute", func() error {
		u, err := getU(operator.HTTPRouteGVK, s.ns(), operator.CRName(s.env.ID))
		if err != nil {
			return err
		}
		hosts, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hostnames")
		if !slices.Equal(hosts, []string{"shop." + mainDomain}) {
			return fmt.Errorf("hostnames = %v", hosts)
		}
		parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
		p := parents[0].(map[string]any)
		if p["name"] != "ployd" || p["namespace"] != systemNS || p["sectionName"] != "https" {
			return fmt.Errorf("parentRefs = %v", parents)
		}
		rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
		be := rules[0].(map[string]any)["backendRefs"].([]any)[0].(map[string]any)
		if be["name"] != "ployd-edge" || be["namespace"] != systemNS || be["port"] != int64(80) {
			return fmt.Errorf("backendRef = %v", be)
		}
		if len(u.GetOwnerReferences()) != 1 || u.GetOwnerReferences()[0].Kind != "Environment" {
			return fmt.Errorf("owners = %v", u.GetOwnerReferences())
		}
		return nil
	})
	eventually(t, "ReferenceGrant", func() error {
		u, err := getU(operator.ReferenceGrantGVK, systemNS, "edge-from-"+s.ns())
		if err != nil {
			return err
		}
		from, _, _ := unstructured.NestedSlice(u.Object, "spec", "from")
		if from[0].(map[string]any)["namespace"] != s.ns() {
			return fmt.Errorf("from = %v", from)
		}
		return nil
	})
	eventually(t, "Gateway", func() error {
		u, err := getU(operator.GatewayGVK, systemNS, "ployd")
		if err != nil {
			return err
		}
		ls, _, _ := unstructured.NestedSlice(u.Object, "spec", "listeners")
		if len(ls) != 3 || ls[2].(map[string]any)["name"] != operator.ListenerDomainsHTTP {
			return fmt.Errorf("listeners = %v", ls)
		}
		http, https := ls[0].(map[string]any), ls[1].(map[string]any)
		if http["protocol"] != "HTTP" || http["hostname"] != "*."+mainDomain || https["protocol"] != "HTTPS" ||
			https["hostname"] != "*."+mainDomain {
			return fmt.Errorf("listeners = %v", ls)
		}
		ref, _, _ := unstructured.NestedSlice(https, "tls", "certificateRefs")
		if ref[0].(map[string]any)["name"] != operator.CertificateSecret {
			return fmt.Errorf("certificateRefs = %v", ref)
		}
		if cls, _, _ := unstructured.NestedString(u.Object, "spec", "gatewayClassName"); cls != "ployd" {
			return fmt.Errorf("class = %q", cls)
		}
		return nil
	})
	eventually(t, "Certificate", func() error {
		u, err := getU(operator.CertificateGVK, systemNS, "ployd-wildcard")
		if err != nil {
			return err
		}
		names, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "dnsNames")
		issuer, _, _ := unstructured.NestedStringMap(u.Object, "spec", "issuerRef")
		secret, _, _ := unstructured.NestedString(u.Object, "spec", "secretName")
		if !slices.Equal(names, []string{"*." + mainDomain}) || issuer["name"] != "ployd-dev-ca" ||
			issuer["kind"] != "ClusterIssuer" || secret != operator.CertificateSecret {
			return fmt.Errorf("certificate = %v", u.Object["spec"])
		}
		return nil
	})
	eventually(t, "HTTPS redirect", func() error {
		u, err := getU(operator.HTTPRouteGVK, systemNS, operator.RedirectRouteName)
		if err != nil {
			return err
		}
		rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
		f := rules[0].(map[string]any)["filters"].([]any)[0].(map[string]any)
		if f["type"] != "RequestRedirect" || f["requestRedirect"].(map[string]any)["scheme"] != "https" {
			return fmt.Errorf("filters = %v", f)
		}
		return nil
	})
	eventually(t, "PloydConfig Ready", func() error {
		var cfg v1alpha1.PloydConfig
		if err := k8sClient.Get(context.Background(), types.NamespacedName{Name: "ployd"}, &cfg); err != nil {
			return err
		}
		if !meta.IsStatusConditionTrue(cfg.Status.Conditions, v1alpha1.ConditionReady) {
			return fmt.Errorf("conditions = %v", cfg.Status.Conditions)
		}
		return nil
	})
}

// A CR edited or deleted by hand is put back to match Postgres; one marked
// ployd.dev/paused is left alone.
func TestHandEditedCRsArePutBack(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "blog")
	rel := seedSucceededBuild(t, s, false)
	eventually(t, "serving", func() error { return serving(s, rel) })

	env, err := getEnv(s)
	if err != nil {
		t.Fatal(err)
	}
	env.Spec.Hostnames = []string{"evil.example.com"}
	env.Spec.ReleaseRef = nil
	if err := k8sClient.Update(ctx, env); err != nil {
		t.Fatal(err)
	}
	eventually(t, "environment put back", func() error {
		env, err := getEnv(s)
		if err != nil {
			return err
		}
		if !slices.Equal(env.Spec.Hostnames, []string{"blog." + mainDomain}) || env.Spec.ReleaseRef == nil ||
			env.Spec.ReleaseRef.Name != operator.CRName(rel.ID) {
			return fmt.Errorf("spec = %+v", env.Spec)
		}
		return nil
	})

	if err := k8sClient.Delete(ctx, &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: s.ns(), Name: "blog"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "project recreated", func() error {
		var p v1alpha1.Project
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: s.ns(), Name: "blog"}, &p); err != nil {
			return err
		}
		if p.DeletionTimestamp != nil {
			return fmt.Errorf("still deleting")
		}
		return nil
	})

	// Paused: a hand edit stays.
	env, err = getEnv(s)
	if err != nil {
		t.Fatal(err)
	}
	env.Annotations = map[string]string{v1alpha1.AnnotationPaused: "debugging"}
	env.Spec.Protected = true
	if err := k8sClient.Update(ctx, env); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	env, err = getEnv(s)
	if err != nil {
		t.Fatal(err)
	}
	if !env.Spec.Protected {
		t.Fatal("paused environment was reconciled")
	}

	// A row gone from Postgres takes its CR with it.
	if _, err := store.Pool.Exec(ctx, `UPDATE environments SET state = 'deleted' WHERE id = $1`, s.env.ID); err != nil {
		t.Fatal(err)
	}
	delete(env.Annotations, v1alpha1.AnnotationPaused)
	if err := k8sClient.Update(ctx, env); err != nil {
		t.Fatal(err)
	}
	eventually(t, "deleted environment's CR removed", func() error {
		env, err := getEnv(s)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err == nil && env.DeletionTimestamp != nil {
			return nil
		}
		return fmt.Errorf("still there: %w", err)
	})
}

// WP-04 acceptance: GC keeps pinned releases and the newest 20; Postgres
// keeps every row (pruned ones get pruned_at).
func TestGCKeepsPinnedAndNewest20(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "docs")
	var rels []db.Release
	for i := range 25 {
		rels = append(rels, seedSucceededBuild(t, s, i < 2)) // the two oldest are pinned
	}
	newest := rels[len(rels)-1]
	eventually(t, "serving the newest", func() error { return serving(s, newest) })

	want := map[string]bool{}
	for _, r := range rels[:2] {
		want[operator.CRName(r.ID)] = true
	}
	for _, r := range rels[5:] {
		want[operator.CRName(r.ID)] = true
	}
	eventually(t, "release CRs after GC", func() error {
		var l v1alpha1.ReleaseList
		if err := k8sClient.List(ctx, &l, client.InNamespace(s.ns()),
			client.MatchingLabels{v1alpha1.LabelEnvironment: s.env.ID}); err != nil {
			return err
		}
		got := map[string]bool{}
		for _, r := range l.Items {
			if r.DeletionTimestamp == nil {
				got[r.Name] = true
			}
		}
		if len(got) != len(want) {
			return fmt.Errorf("%d release CRs, want %d", len(got), len(want))
		}
		for n := range want {
			if !got[n] {
				return fmt.Errorf("missing %s", n)
			}
		}
		return nil
	})
	var total, pruned int
	if err := store.Pool.QueryRow(ctx, `SELECT count(*), count(pruned_at) FROM releases WHERE environment_id = $1`,
		s.env.ID).Scan(&total, &pruned); err != nil {
		t.Fatal(err)
	}
	if total != 25 || pruned != 3 {
		t.Fatalf("releases: %d rows, %d pruned; want 25 and 3", total, pruned)
	}
	for _, r := range rels[2:5] {
		var at *time.Time
		if err := store.Pool.QueryRow(ctx, `SELECT pruned_at FROM releases WHERE id = $1`, r.ID).Scan(&at); err != nil || at == nil {
			t.Fatalf("%s not pruned (%v)", r.ID, err)
		}
	}
}
