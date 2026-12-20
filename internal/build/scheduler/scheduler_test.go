// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package scheduler_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/logs"
	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/pods"
	"github.com/thebluefowl/ployd/internal/build/scheduler"
	"github.com/thebluefowl/ployd/internal/build/source"
	"github.com/thebluefowl/ployd/internal/build/turbocache"
	"github.com/thebluefowl/ployd/internal/bundle"
	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/migrations"
)

// ---- fakes ----

// fakeRunner plays build pods. outcome decides each attempt's end state;
// a succeeding pod writes its manifest, as ployd-sync would.
type fakeRunner struct {
	mu      sync.Mutex
	objects objstore.Store
	specs   []pods.Spec
	deleted []string
	logLine string
	outcome func(s pods.Spec) pods.State
	block   chan struct{} // when set, pods stay running until closed
}

func (f *fakeRunner) Start(_ context.Context, s pods.Spec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs = append(f.specs, s)
	return pods.PodName(s.BuildID, s.Attempt), nil
}

func (f *fakeRunner) spec(pod string) pods.Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.specs {
		if pods.PodName(s.BuildID, s.Attempt) == pod {
			return s
		}
	}
	panic("no pod " + pod)
}

func (f *fakeRunner) State(ctx context.Context, pod string) (pods.State, error) {
	if f.block != nil {
		select {
		case <-f.block:
		default:
			return pods.State{Phase: pods.Running, Node: "node-a"}, nil
		}
	}
	s := f.spec(pod)
	st := pods.State{Phase: pods.Succeeded, Node: "node-a"}
	if f.outcome != nil {
		st = f.outcome(s)
	}
	if st.Phase == pods.Succeeded {
		_ = f.objects.Put(ctx, scheduler.ManifestKey(s.ReleaseID), []byte(`{"version":1,"releaseId":"`+s.ReleaseID+`","files":{}}`), "")
	}
	return st, nil
}

func (f *fakeRunner) Logs(_ context.Context, pod string, _ bool) (io.ReadCloser, error) {
	s := f.spec(pod)
	line := f.logLine
	for k, v := range s.BuildEnv {
		line += fmt.Sprintf("%s=%s\n", k, v)
	}
	return io.NopCloser(strings.NewReader(fmt.Sprintf("building %s attempt %d\n%s", s.BuildID, s.Attempt, line))), nil
}

func (f *fakeRunner) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeRunner) started() []pods.Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pods.Spec(nil), f.specs...)
}

type fakeSource struct {
	mu    sync.Mutex
	trees map[string][]byte // sha -> tarball
}

func (f *fakeSource) Token(context.Context, source.Repo) (source.Token, error) {
	return source.Token{Value: "ghs_faketoken123", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (f *fakeSource) URL(r source.Repo, sha string) string {
	return "http://github.test/repos/" + r.Owner + "/" + r.Name + "/tarball/" + sha
}

func (f *fakeSource) Fetch(_ context.Context, _ source.Repo, sha string, _ source.Token) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.trees[sha]
	if !ok {
		return nil, fmt.Errorf("no tarball for %s", sha)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// ---- fixture ----

type fx struct {
	t       *testing.T
	store   *db.Store
	team    db.Team
	project db.Project
	prod    db.Environment
	runner  *fakeRunner
	src     *fakeSource
	objects objstore.Store
	sched   *scheduler.Scheduler
}

func sha(n int) string { return fmt.Sprintf("%040x", n) }

func viteTree(t *testing.T, mainJS string) []byte {
	return buildtest.TarGz(t, map[string]string{
		"package.json":      `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"^7"}}`,
		"package-lock.json": `{}`,
		"src/main.js":       mainJS,
	})
}

func newFx(t *testing.T) *fx {
	t.Helper()
	url := dbtest.NewDatabase(t)
	ctx := context.Background()
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	k := make([]byte, envelope.KeySize)
	_, _ = rand.Read(k)
	ks, err := envelope.NewStaticKeys("k1", map[string][]byte{"k1": k})
	if err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, url, envelope.NewLocal(ks))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	team, err := store.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Projects.Create(ctx, db.NewProject(team.ID, "web", "Web", "acme", "web", 42, "main"))
	if err != nil {
		t.Fatal(err)
	}
	env, err := store.Environments.Create(ctx, db.Environment{ProjectID: p.ID, Kind: "production", Hostname: "web.ployd.test"})
	if err != nil {
		t.Fatal(err)
	}
	var objects objstore.Store = objstore.NewMemory()
	if ep := os.Getenv("PLOYD_TEST_S3_ENDPOINT"); ep != "" {
		objects = &objstore.S3{Endpoint: ep, Bucket: firstNonEmpty(os.Getenv("PLOYD_TEST_S3_BUCKET"), "ployd-sync-test"),
			Region: "us-east-1", AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY")}
	}
	f := &fx{t: t, store: store, team: team, project: p, prod: env, objects: objects,
		runner: &fakeRunner{objects: objects}, src: &fakeSource{trees: map[string][]byte{}}}
	f.sched = scheduler.New(store, f.runner, f.src, f.src, objects, scheduler.Config{
		Owner: "127.0.0.1:0", Images: map[string]string{"24": "ployd.local/ployd-builder:e2e"},
		BaseImageDigest: "sha256:base", BuilderVersion: "test", PollInterval: 5 * time.Millisecond, MaxConcurrent: 4, StartTimeout: 100 * time.Millisecond,
		S3: pods.S3{SecretKey: "s3-secret-key"},
	})
	return f
}

func (f *fx) queue(branch string, pr *int, commit int, tree []byte, fork bool) db.Build {
	f.t.Helper()
	f.src.mu.Lock()
	f.src.trees[sha(commit)] = tree
	f.src.mu.Unlock()
	trig := "push"
	if pr != nil {
		trig = "pull_request"
	}
	status := "queued"
	if fork {
		status = "awaiting_approval"
	}
	b, err := f.store.Builds.Create(context.Background(), db.Build{ProjectID: f.project.ID, CommitSHA: sha(commit),
		Branch: branch, PRNumber: pr, FromFork: fork, Trigger: trig, Status: status})
	if err != nil {
		f.t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // distinct created_at
	return b
}

func (f *fx) tick() {
	f.t.Helper()
	if _, err := f.sched.Tick(context.Background()); err != nil {
		f.t.Fatal(err)
	}
	f.sched.Wait()
}

func (f *fx) job(id string) db.BuildJob {
	f.t.Helper()
	j, err := f.store.Builds.GetJob(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

func (f *fx) events() []db.Event {
	f.t.Helper()
	ev, err := f.store.Events.ListAfter(context.Background(), f.team.ID, 0, 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	return ev
}

var eventSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	b, err := contracts.FS.ReadFile(contracts.EventsSchema)
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(contracts.EventsSchema, doc); err != nil {
		return nil, err
	}
	return c.Compile(contracts.EventsSchema)
})

// checkEvents validates every event against contracts/events.schema.json
// and returns their types in order.
func (f *fx) checkEvents() []string {
	f.t.Helper()
	s, err := eventSchema()
	if err != nil {
		f.t.Fatal(err)
	}
	var types []string
	for _, e := range f.events() {
		m := map[string]any{"id": e.ID, "type": e.Type, "occurredAt": e.OccurredAt.UTC().Format(time.RFC3339Nano),
			"teamId": e.TeamID, "actor": e.Actor, "data": e.Data}
		if e.ProjectID != nil {
			m["projectId"] = *e.ProjectID
		}
		if e.EnvironmentID != nil {
			m["environmentId"] = *e.EnvironmentID
		}
		raw, _ := json.Marshal(m)
		v, _ := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err := s.Validate(v); err != nil {
			f.t.Errorf("event %s does not match the schema: %v\n%s", e.Type, err, raw)
		}
		types = append(types, e.Type+":"+fmt.Sprint(e.Data["reason"]))
	}
	return types
}

func ptr[T any](v T) *T { return &v }

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---- tests ----

func TestSuccessPublishesReleaseInOneTransaction(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	if _, err := f.store.EnvVars.Create(ctx, db.EnvVar{ProjectID: f.project.ID, Key: "VITE_SECRET", Value: "build-secret-123",
		Kind: "build", Scope: "production"}); err != nil {
		t.Fatal(err)
	}
	f.runner.logLine = "token ghs_faketoken123 leaked?\n"
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	f.tick()

	j := f.job(b.ID)
	if j.Status != "succeeded" || j.ReleaseID == nil || j.ManifestKey == nil || *j.ManifestKey != "manifests/"+*j.ReleaseID+".json" ||
		j.BuildKey == nil || j.EnvironmentID == nil || *j.EnvironmentID != f.prod.ID || j.Attempts != 1 {
		t.Fatalf("build row %+v", j)
	}
	rel, err := f.store.Releases.Get(ctx, *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Source != "deploy" || rel.Workload != "spa" || rel.BuildID == nil || *rel.BuildID != b.ID ||
		rel.ResolvedConfig["framework"] != "vite" || rel.ResolvedConfig["manifestKey"] != *j.ManifestKey || rel.EnvSnapshotHash == nil {
		t.Fatalf("release %+v", rel)
	}
	env, _ := f.store.Environments.Get(ctx, f.prod.ID)
	if env.CurrentReleaseID == nil || *env.CurrentReleaseID != rel.ID {
		t.Fatal("environment does not point at the release")
	}
	var kinds []string
	rows, _ := f.store.Pool.Query(ctx, `SELECT kind || ':' || object_id FROM outbox ORDER BY id`)
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		kinds = append(kinds, s)
	}
	rows.Close()
	if strings.Join(kinds, ",") != "release:"+rel.ID+",environment:"+f.prod.ID {
		t.Fatalf("outbox %v", kinds)
	}
	if got := strings.Join(f.checkEvents(), ","); got != "build.started:<nil>,build.succeeded:<nil>" {
		t.Fatalf("events %s", got)
	}

	// The pod got the build env and the source; the log has neither secret.
	spec := f.runner.started()[0]
	if spec.BuildEnv["VITE_SECRET"] != "build-secret-123" || spec.Token != "ghs_faketoken123" || spec.MemoryMiB != 4096 ||
		!strings.Contains(spec.SourceURL, sha(1)) || spec.ReleaseID != *j.ReleaseID || spec.Image != "ployd.local/ployd-builder:e2e" {
		t.Fatalf("spec %+v", spec)
	}
	logb, err := f.objects.Get(ctx, scheduler.LogKey(b.ID))
	if err != nil {
		t.Fatal("log not persisted:", err)
	}
	if strings.Contains(string(logb), "build-secret-123") || strings.Contains(string(logb), "ghs_faketoken123") ||
		!strings.Contains(string(logb), "VITE_SECRET="+logs.Mask) || !strings.Contains(string(logb), "Build succeeded") {
		t.Fatalf("log:\n%s", logb)
	}
	if len(f.runner.deleted) == 0 {
		t.Error("pod not deleted after the build")
	}
}

// WP-05 acceptance: the same tree pushed twice builds once.
func TestSameTreeBuildsOnce(t *testing.T) {
	f := newFx(t)
	first := f.queue("main", nil, 1, viteTree(t, "same"), false)
	f.tick()
	second := f.queue("main", nil, 2, viteTree(t, "same"), false) // another commit, same tree
	f.tick()
	if n := len(f.runner.started()); n != 1 {
		t.Fatalf("%d pods for one tree", n)
	}
	a, b := f.job(first.ID), f.job(second.ID)
	if b.Status != "succeeded" || b.ReusedReleaseID == nil || *b.ReusedReleaseID != *a.ReleaseID || *a.BuildKey != *b.BuildKey {
		t.Fatalf("second build %+v", b)
	}
	ev := f.events()
	last := ev[len(ev)-1]
	if last.Type != "build.succeeded" || last.Data["reused"] != true {
		t.Fatalf("last event %+v", last)
	}
	// A changed tree builds again.
	f.queue("main", nil, 3, viteTree(t, "changed"), false)
	f.tick()
	if n := len(f.runner.started()); n != 2 {
		t.Fatalf("changed tree: %d pods", n)
	}
	f.checkEvents()
}

// A preview's release reused by production gets a release of its own with
// a copy of the manifest (the edge looks manifests up by release id).
func TestReuseAcrossEnvironments(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	prev, err := f.store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "preview", RefPR: ptr(7),
		Hostname: "web-pr-7.ployd.test"})
	if err != nil {
		t.Fatal(err)
	}
	pr := f.queue("feature", ptr(7), 1, viteTree(t, "x"), false)
	f.tick()
	main := f.queue("main", nil, 2, viteTree(t, "x"), false)
	f.tick()
	a, b := f.job(pr.ID), f.job(main.ID)
	if *a.EnvironmentID != prev.ID || *b.EnvironmentID != f.prod.ID {
		t.Fatal("environments")
	}
	if len(f.runner.started()) != 1 || b.ReusedReleaseID == nil || *b.ReusedReleaseID != *a.ReleaseID {
		t.Fatalf("reuse: %+v", b)
	}
	m, err := f.objects.Get(ctx, scheduler.ManifestKey(*b.ReleaseID))
	if err != nil || !strings.Contains(string(m), *b.ReleaseID) {
		t.Fatalf("copied manifest %s %v", m, err)
	}
	env, _ := f.store.Environments.Get(ctx, f.prod.ID)
	if *env.CurrentReleaseID != *b.ReleaseID {
		t.Fatal("production not switched")
	}
}

func TestPriorityProductionThenPRThenBranch(t *testing.T) {
	f := newFx(t)
	f.sched = scheduler.New(f.store, f.runner, f.src, f.src, f.objects, scheduler.Config{Owner: "x",
		Images: map[string]string{"24": "img"}, MaxConcurrent: 1, PollInterval: 5 * time.Millisecond})
	branch := f.queue("topic", nil, 1, viteTree(t, "1"), false)
	pr := f.queue("feature", ptr(3), 2, viteTree(t, "2"), false)
	prod := f.queue("main", nil, 3, viteTree(t, "3"), false)
	var order []string
	for range 3 {
		f.tick()
		s := f.runner.started()
		order = append(order, s[len(s)-1].BuildID)
	}
	if order[0] != prod.ID || order[1] != pr.ID || order[2] != branch.ID {
		t.Fatalf("order %v, want prod %s, pr %s, branch %s", order, prod.ID, pr.ID, branch.ID)
	}
}

func TestClaimSkipsLockedRows(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	a := f.queue("main", nil, 1, viteTree(t, "1"), false)
	b := f.queue("other", nil, 2, viteTree(t, "2"), false)
	tx, err := f.store.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Another replica holds the first row's lock.
	if _, err := tx.Exec(ctx, `SELECT id FROM builds WHERE id = $1 FOR UPDATE`, a.ID); err != nil {
		t.Fatal(err)
	}
	got, err := f.store.Builds.ClaimNext(ctx, "me", db.NewID(db.PrefixRelease), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != b.ID {
		t.Fatalf("claimed %s, want the unlocked %s", got.ID, b.ID)
	}
}

// A newer push to the same branch cancels the older build, queued or
// running.
func TestNewerPushSupersedes(t *testing.T) {
	f := newFx(t)
	f.runner.block = make(chan struct{})
	old := f.queue("main", nil, 1, viteTree(t, "1"), false)
	if _, err := f.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.runner.started()) == 1 })
	queuedOld := f.queue("topic", nil, 2, viteTree(t, "2"), false)
	f.queue("topic", nil, 3, viteTree(t, "3"), false)
	f.queue("main", nil, 4, viteTree(t, "4"), false)
	if _, err := f.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return f.job(old.ID).Status == "cancelled" })
	close(f.runner.block)
	f.sched.Wait()
	if j := f.job(old.ID); j.Status != "cancelled" || *j.FailureReason != "superseded" {
		t.Fatalf("old running build %+v", j)
	}
	if j := f.job(queuedOld.ID); j.Status != "cancelled" {
		t.Fatalf("old queued build %+v", j)
	}
	deleted := strings.Join(f.runner.deleted, ",")
	if !strings.Contains(deleted, old.ID) {
		t.Fatalf("running pod not deleted: %s", deleted)
	}
	n := 0
	for _, e := range f.checkEvents() {
		if e == "build.failed:superseded" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("superseded events: %v", f.checkEvents())
	}
	for _, e := range f.events() {
		if e.Type == "build.succeeded" && e.Data["buildId"] == old.ID {
			t.Fatal("superseded build published")
		}
	}
}

// WP-05 acceptance (scheduler side): a builder killed mid-build is retried
// on another node and succeeds.
func TestLostBuilderRetriesOnAnotherNode(t *testing.T) {
	f := newFx(t)
	f.runner.outcome = func(s pods.Spec) pods.State {
		if s.Attempt == 1 {
			return pods.State{Phase: pods.Lost, Node: "node-a", Reason: pods.ReasonLost, Message: "pod evicted"}
		}
		return pods.State{Phase: pods.Succeeded, Node: "node-b"}
	}
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	f.tick()
	specs := f.runner.started()
	if len(specs) != 2 || specs[1].Attempt != 2 || len(specs[1].AvoidNodes) != 1 || specs[1].AvoidNodes[0] != "node-a" ||
		specs[0].ReleaseID != specs[1].ReleaseID {
		t.Fatalf("specs %+v", specs)
	}
	if j := f.job(b.ID); j.Status != "succeeded" || j.Attempts != 2 || *j.NodeName != "node-b" {
		t.Fatalf("build %+v", j)
	}
}

func TestLostTwiceFails(t *testing.T) {
	f := newFx(t)
	f.runner.outcome = func(pods.Spec) pods.State {
		return pods.State{Phase: pods.Lost, Node: "n", Reason: pods.ReasonLost, Message: "node gone"}
	}
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	f.tick()
	if j := f.job(b.ID); j.Status != "failed" || len(f.runner.started()) != scheduler.MaxAttempts {
		t.Fatalf("build %+v after %d pods", j, len(f.runner.started()))
	}
	types := f.checkEvents()
	if types[len(types)-1] != "build.failed:builder_lost" {
		t.Fatalf("events %v", types)
	}
}

func TestOutOfMemoryFails(t *testing.T) {
	f := newFx(t)
	f.runner.outcome = func(pods.Spec) pods.State {
		return pods.State{Phase: pods.Failed, Reason: pods.ReasonOutOfMemory, Message: "the build ran out of memory"}
	}
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "failed" || !strings.Contains(*j.FailureReason, "memory") {
		t.Fatalf("build %+v", j)
	}
	if types := f.checkEvents(); types[len(types)-1] != "build.failed:out_of_memory" {
		t.Fatalf("events %v", types)
	}
	env, _ := f.store.Environments.Get(context.Background(), f.prod.ID)
	if env.CurrentReleaseID != nil {
		t.Fatal("failed build published a release")
	}
}

// WP-05 acceptance: a fork PR builds only after approval and never gets
// the project's secrets.
func TestForkBuildNeedsApprovalAndGetsNoSecrets(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	for _, kind := range []string{"build", "runtime_public"} {
		if _, err := f.store.EnvVars.Create(ctx, db.EnvVar{ProjectID: f.project.ID, Key: "K_" + strings.ToUpper(kind[:3]),
			Value: "fork-must-not-see", Kind: kind, Scope: "preview"}); err != nil {
			t.Fatal(err)
		}
	}
	b := f.queue("fork-branch", ptr(9), 1, viteTree(t, "fork"), true)
	f.tick()
	if len(f.runner.started()) != 0 || f.job(b.ID).Status != "awaiting_approval" {
		t.Fatal("unapproved fork build ran")
	}
	// Even queued, an unapproved fork does not run.
	if err := f.store.Builds.SetStatus(ctx, b.ID, "queued"); err != nil {
		t.Fatal(err)
	}
	f.tick()
	if len(f.runner.started()) != 0 {
		t.Fatal("queued but unapproved fork build ran")
	}
	if _, err := f.store.Builds.Approve(ctx, b.ID, "usr_approver", time.Now()); err != nil {
		t.Fatal(err)
	}
	f.tick()
	specs := f.runner.started()
	if len(specs) != 1 || len(specs[0].BuildEnv) != 0 || strings.Contains(specs[0].Plan, "fork-must-not-see") {
		t.Fatalf("fork spec %+v", specs)
	}
	if j := f.job(b.ID); j.Status != "succeeded" || j.Approval != "approved" {
		t.Fatalf("fork build %+v", j)
	}
}

func TestCancelledRunningBuild(t *testing.T) {
	f := newFx(t)
	f.runner.block = make(chan struct{})
	defer close(f.runner.block)
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	if _, err := f.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.runner.started()) == 1 })
	// The API cancels it.
	if err := f.store.Builds.SetStatus(context.Background(), b.ID, "cancelled"); err != nil {
		t.Fatal(err)
	}
	f.sched.Wait()
	if !strings.Contains(strings.Join(f.runner.deleted, ","), b.ID) {
		t.Fatal("pod not deleted")
	}
	if types := f.checkEvents(); types[len(types)-1] != "build.failed:cancelled" {
		t.Fatalf("events %v", types)
	}
}

const testDigest = "sha256:5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f"

func expressTree(t *testing.T, server string) []byte {
	return buildtest.TarGz(t, map[string]string{
		"package.json":      `{"scripts":{"start":"node server.js"},"dependencies":{"express":"^5"}}`,
		"package-lock.json": `{}`,
		"server.js":         server,
		"ployd.toml":        "[server]\nport = 8080\nhealth_path = \"/healthz\"\n",
	})
}

// serverFx is newFx with a registry, whose pods report a pushed digest.
func serverFx(t *testing.T) *fx {
	f := newFx(t)
	f.sched = scheduler.New(f.store, f.runner, f.src, f.src, f.objects, scheduler.Config{
		Owner: "127.0.0.1:0", Images: map[string]string{"24": "ployd.local/ployd-builder:e2e"},
		BaseImageDigest: "sha256:base", BuilderVersion: "test", PollInterval: 5 * time.Millisecond, MaxConcurrent: 4,
		Registry: "ployd-registry.ployd-system:5000", RegistryInsecure: true,
	})
	f.runner.outcome = func(pods.Spec) pods.State {
		return pods.State{Phase: pods.Succeeded, Node: "node-a", Result: `{"imageDigest":"` + testDigest + `"}`}
	}
	return f
}

// WP-13: a server build runs one pod with the image reference, records
// the pushed digest on the build row and publishes a node-server release
// with the image by digest, port and health path, in one transaction.
func TestServerBuildPublishesNodeServerRelease(t *testing.T) {
	f := serverFx(t)
	ctx := context.Background()
	if _, err := f.store.EnvVars.Create(ctx, db.EnvVar{ProjectID: f.project.ID, Key: "NPM_TOKEN", Value: "npm-secret-1",
		Kind: "build", Scope: "production"}); err != nil {
		t.Fatal(err)
	}
	b := f.queue("main", nil, 1, expressTree(t, "v1"), false)
	f.tick()

	specs := f.runner.started()
	if len(specs) != 1 || specs[0].ServerImage == nil {
		t.Fatalf("specs %+v", specs)
	}
	repo := "ployd-registry.ployd-system:5000/acme/web"
	j := f.job(b.ID)
	if si := specs[0].ServerImage; si.Ref != repo+":"+*j.ReleaseID || !si.Insecure || specs[0].BuildEnv["NPM_TOKEN"] != "npm-secret-1" {
		t.Fatalf("server image %+v env %v", si, specs[0].BuildEnv)
	}
	if j.Status != "succeeded" || j.ManifestKey != nil {
		t.Fatalf("build row %+v", j)
	}
	row, err := f.store.Builds.Get(ctx, b.ID)
	if err != nil || row.ImageDigest == nil || *row.ImageDigest != testDigest {
		t.Fatalf("image digest on the build row: %+v %v", row.ImageDigest, err)
	}
	rel, err := f.store.Releases.Get(ctx, *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Workload != "node-server" || rel.ImageRef == nil || *rel.ImageRef != repo+"@"+testDigest || rel.Port != 8080 ||
		rel.HealthPath == nil || *rel.HealthPath != "/healthz" || rel.ResolvedConfig["imageRef"] != *rel.ImageRef ||
		rel.ResolvedConfig["manifestKey"] != nil {
		t.Fatalf("release %+v", rel)
	}
	env, _ := f.store.Environments.Get(ctx, f.prod.ID)
	if env.CurrentReleaseID == nil || *env.CurrentReleaseID != rel.ID {
		t.Fatal("environment does not point at the release")
	}
	if got := strings.Join(f.checkEvents(), ","); got != "build.started:<nil>,build.succeeded:<nil>" {
		t.Fatalf("events %s", got)
	}

	// The same tree again reuses the image, no pod.
	again := f.queue("main", nil, 2, expressTree(t, "v1"), false)
	f.tick()
	if n := len(f.runner.started()); n != 1 {
		t.Fatalf("%d pods for one tree", n)
	}
	if a := f.job(again.ID); a.Status != "succeeded" || a.ReusedReleaseID == nil || *a.ReusedReleaseID != rel.ID {
		t.Fatalf("reuse %+v", a)
	}
}

// WP-19a: a production release whose ployd.toml has HTTP jobs is
// published with the project's CRON_SECRET already in its runtime env, so
// the env the operator renders for its first rollout has it (the jobs are
// imported only after build.succeeded). A preview makes none.
func TestHTTPJobsGetCronSecretBeforeTheRelease(t *testing.T) {
	f := serverFx(t)
	ctx := context.Background()
	tree := func(v string) []byte {
		return buildtest.TarGz(t, map[string]string{
			"package.json":      `{"scripts":{"start":"node server.js"},"dependencies":{"express":"^5"}}`,
			"package-lock.json": `{}`,
			"server.js":         v,
			"ployd.toml": "[server]\nport = 8080\nhealth_path = \"/healthz\"\n\n" +
				"[[jobs]]\nname = \"refresh\"\nschedule = \"*/30 * * * *\"\npath = \"/api/cron/refresh\"\n",
		})
	}
	cronSecret := func() []db.EnvVar {
		vars, err := f.store.EnvVars.ListByProject(ctx, f.project.ID)
		if err != nil {
			t.Fatal(err)
		}
		var out []db.EnvVar
		for _, v := range vars {
			if v.Key == "CRON_SECRET" {
				out = append(out, v)
			}
		}
		return out
	}
	if _, err := f.store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "preview", RefPR: ptr(4),
		Hostname: "web-pr-4.ployd.test"}); err != nil {
		t.Fatal(err)
	}
	pr := f.queue("feature", ptr(4), 1, tree("pr"), false)
	f.tick()
	if j := f.job(pr.ID); j.Status != "succeeded" || len(cronSecret()) != 0 {
		t.Fatalf("preview build %+v made %v", j, cronSecret())
	}
	b := f.queue("main", nil, 2, tree("v1"), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" {
		t.Fatalf("build %+v", j)
	}
	got := cronSecret()
	if len(got) != 1 || got[0].Kind != "runtime" || got[0].Scope != "production" {
		t.Fatalf("CRON_SECRET %+v", got)
	}
	rel, err := f.store.Releases.Get(ctx, *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].CreatedAt.After(rel.CreatedAt) {
		t.Fatalf("CRON_SECRET made at %s, after the release (%s)", got[0].CreatedAt, rel.CreatedAt)
	}
	// The next build keeps the same secret.
	b2 := f.queue("main", nil, 3, tree("v2"), false)
	f.tick()
	if j := f.job(b2.ID); j.Status != "succeeded" || len(cronSecret()) != 1 {
		t.Fatalf("second build %+v: %v", j, cronSecret())
	}
}

// A preview's server release reused in production: a new release naming
// the same image by digest.
func TestServerReuseAcrossEnvironments(t *testing.T) {
	f := serverFx(t)
	ctx := context.Background()
	if _, err := f.store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "preview", RefPR: ptr(7),
		Hostname: "web-pr-7.ployd.test"}); err != nil {
		t.Fatal(err)
	}
	pr := f.queue("feature", ptr(7), 1, expressTree(t, "x"), false)
	f.tick()
	main := f.queue("main", nil, 2, expressTree(t, "x"), false)
	f.tick()
	a, b := f.job(pr.ID), f.job(main.ID)
	if len(f.runner.started()) != 1 || b.ReusedReleaseID == nil || *b.ReusedReleaseID != *a.ReleaseID {
		t.Fatalf("reuse: %+v", b)
	}
	ra, _ := f.store.Releases.Get(ctx, *a.ReleaseID)
	rb, err := f.store.Releases.Get(ctx, *b.ReleaseID)
	if err != nil || rb.ID == ra.ID || rb.ImageRef == nil || *rb.ImageRef != *ra.ImageRef || rb.Port != 8080 {
		t.Fatalf("production release %+v %v", rb, err)
	}
}

func TestServerBuildFailures(t *testing.T) {
	// No registry configured: refused before any pod.
	f := newFx(t)
	b := f.queue("main", nil, 1, expressTree(t, "x"), false)
	f.tick()
	if j := f.job(b.ID); j.Status != "failed" || !strings.Contains(*j.FailureReason, "registry") || len(f.runner.started()) != 0 {
		t.Fatalf("build %+v", j)
	}
	// A pod that ends without a digest fails the build and publishes nothing.
	f = serverFx(t)
	f.runner.outcome = func(pods.Spec) pods.State { return pods.State{Phase: pods.Succeeded, Result: "garbage"} }
	b = f.queue("main", nil, 1, expressTree(t, "x"), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "failed" || !strings.Contains(*j.FailureReason, "digest") {
		t.Fatalf("build %+v", j)
	}
	if env, _ := f.store.Environments.Get(context.Background(), f.prod.ID); env.CurrentReleaseID != nil {
		t.Fatal("published a release without an image")
	}
}

func TestAdoptsStaleRunningBuild(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	// A replica that died after claiming.
	if _, err := f.store.Builds.ClaimNext(ctx, "dead:8080", db.NewID(db.PrefixRelease), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Pool.Exec(ctx, `UPDATE builds SET heartbeat_at = now() - interval '1 hour', attempts = 1 WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" || *j.ClaimedBy != "127.0.0.1:0" {
		t.Fatalf("build %+v", j)
	}
	if s := f.runner.started(); len(s) != 1 || s[0].Attempt != 1 {
		t.Fatalf("resumed attempt %+v", s)
	}
}

func TestLogEndpoint(t *testing.T) {
	f := newFx(t)
	f.runner.block = make(chan struct{})
	srv := httptest.NewServer(f.sched.Handler())
	defer srv.Close()
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	if _, err := f.sched.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(f.runner.started()) == 1 })

	got := make(chan string, 1)
	go func() {
		resp, err := srv.Client().Get(srv.URL + "/builds/" + b.ID + "/logs?follow=1")
		if err != nil {
			got <- err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		all, _ := io.ReadAll(resp.Body)
		got <- string(all)
	}()
	time.Sleep(50 * time.Millisecond)
	close(f.runner.block)
	f.sched.Wait()
	select {
	case s := <-got:
		if !strings.Contains(s, "building "+b.ID) || !strings.Contains(s, "Build succeeded") {
			t.Fatalf("followed log:\n%s", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not end with the build")
	}
	// Finished: from object storage.
	resp, err := srv.Client().Get(srv.URL + "/builds/" + b.ID + "/logs")
	if err != nil {
		t.Fatal(err)
	}
	all, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(all), "Build succeeded") {
		t.Fatalf("stored log:\n%s", all)
	}
	for path, code := range map[string]int{"/builds/nope/logs": 400, "/builds/bld_00000000000000000000000000/logs": 404, "/healthz": 200, "/readyz": 200} {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != code {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, code)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func nextTree(t *testing.T, v string) []byte {
	return buildtest.TarGz(t, map[string]string{
		"package.json":          `{"scripts":{"build":"next build"},"dependencies":{"next":"14.2.35","react":"18","react-dom":"18"},"engines":{"node":"^26"}}`,
		"package-lock.json":     `{}`,
		"app/api/slow/route.ts": "export const maxDuration = 120; // " + v + "\n",
		"app/api/fast/route.ts": "export const maxDuration = 10;\n",
		"public/favicon.ico":    "x",
	})
}

// WP-15: a Next.js server build records the static manifest the pod
// uploaded, public/'s paths, the route timeout from maxDuration and the
// framework on the release; a reuse keeps them. Node.js 26 builds on the
// only builder image (the image's Node.js comes from its base image).
func TestNextBuildRecordsStaticManifest(t *testing.T) {
	f := serverFx(t)
	ctx := context.Background()
	f.runner.outcome = func(pods.Spec) pods.State {
		return pods.State{Phase: pods.Succeeded, Node: "node-a", Result: `{"imageDigest":"` + testDigest +
			`","staticManifest":true,"staticPaths":["/favicon.ico","/bad path","/robots.txt"]}`}
	}
	b := f.queue("main", nil, 1, nextTree(t, "a"), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" {
		t.Fatalf("build %+v", j)
	}
	specs := f.runner.started()
	if len(specs) != 1 || specs[0].Image != "ployd.local/ployd-builder:e2e" || !strings.Contains(specs[0].Plan, `"node":"26"`) ||
		!strings.Contains(specs[0].Plan, `"builder":"next-standalone"`) {
		t.Fatalf("spec %+v", specs)
	}
	rel, err := f.store.Releases.Get(ctx, *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	wantKey := scheduler.ManifestKey(rel.ID)
	if rel.StaticManifestKey == nil || *rel.StaticManifestKey != wantKey || rel.RouteTimeoutSeconds == nil ||
		*rel.RouteTimeoutSeconds != 120 || rel.Framework == nil || *rel.Framework != "nextjs" ||
		rel.ResolvedConfig["staticManifestKey"] != wantKey {
		t.Fatalf("release %+v", rel)
	}
	if sp, _ := rel.ResolvedConfig["staticPaths"].([]any); len(sp) != 2 || sp[0] != "/favicon.ico" || sp[1] != "/robots.txt" {
		t.Fatalf("static paths %v", rel.ResolvedConfig["staticPaths"])
	}
	// A preview of the same tree reuses the image and the static manifest.
	if _, err := f.store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "preview", RefPR: ptr(9),
		Hostname: "web-pr-9.ployd.test"}); err != nil {
		t.Fatal(err)
	}
	pr := f.queue("feature", ptr(9), 2, nextTree(t, "a"), false)
	f.tick()
	p := f.job(pr.ID)
	rp, err := f.store.Releases.Get(ctx, *p.ReleaseID)
	if err != nil || len(f.runner.started()) != 1 || rp.StaticManifestKey == nil || *rp.StaticManifestKey != wantKey ||
		rp.Framework == nil || *rp.Framework != "nextjs" {
		t.Fatalf("reused release %+v %v", rp, err)
	}
	// An SPA release records its framework and no static manifest.
	f2 := newFx(t)
	sb := f2.queue("main", nil, 1, viteTree(t, "1"), false)
	f2.tick()
	sr, err := f2.store.Releases.Get(ctx, *f2.job(sb.ID).ReleaseID)
	if err != nil || sr.Framework == nil || *sr.Framework != "vite" || sr.StaticManifestKey != nil || sr.RouteTimeoutSeconds != nil {
		t.Fatalf("spa release %+v %v", sr, err)
	}
}

// A pod that never gets scheduled fails the build with the scheduler's
// reason instead of leaving it running.
func TestUnschedulablePodFailsTheBuild(t *testing.T) {
	f := newFx(t)
	f.runner.outcome = func(pods.Spec) pods.State {
		return pods.State{Phase: pods.Pending, Message: "Unschedulable: 0/1 nodes are available: 1 Insufficient memory."}
	}
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "failed" || j.FailureReason == nil || !strings.Contains(*j.FailureReason, "Insufficient memory") {
		t.Fatalf("build %+v", j)
	}
	if types := f.checkEvents(); types[len(types)-1] != "build.failed:timed_out" {
		t.Fatalf("events %v", types)
	}
}

// The limit holds across replicas: a second scheduler claims nothing while
// the first runs MaxConcurrent builds.
func TestMaxConcurrentIsGlobal(t *testing.T) {
	f := newFx(t)
	f.runner.block = make(chan struct{})
	defer close(f.runner.block)
	for i := 1; i <= 5; i++ {
		f.queue(fmt.Sprintf("b%d", i), nil, i, viteTree(t, fmt.Sprint(i)), false)
	}
	if n, err := f.sched.Tick(context.Background()); err != nil || n != 4 {
		t.Fatalf("started %d, %v", n, err)
	}
	other := scheduler.New(f.store, f.runner, f.src, f.src, f.objects, scheduler.Config{
		Owner: "127.0.0.2:0", Images: map[string]string{"24": "img"}, MaxConcurrent: 4})
	if n, err := other.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("second replica started %d, %v", n, err)
	}
}

// A build that prints without a newline does not grow the scheduler's
// memory past the line cap.
func TestHugeLogLineIsCut(t *testing.T) {
	f := newFx(t)
	f.runner.logLine = strings.Repeat("x", 3<<20)
	b := f.queue("main", nil, 1, viteTree(t, "1"), false)
	f.tick()
	rd, err := f.sched.ReadLog(context.Background(), b.ID)
	if err != nil {
		t.Skip("no object storage:", err)
	}
	got, _ := io.ReadAll(rd)
	if len(got) > 2<<20 || !strings.Contains(string(got), "line cut") {
		t.Fatalf("log is %d bytes", len(got))
	}
}

func TestTurboCacheEnv(t *testing.T) {
	f := newFx(t)
	key := []byte("0123456789abcdef0123456789abcdef")
	f.sched = scheduler.New(f.store, f.runner, f.src, f.src, f.objects, scheduler.Config{
		Owner: "127.0.0.1:0", Images: map[string]string{"24": "ployd.local/ployd-builder:e2e"},
		BaseImageDigest: "sha256:base", BuilderVersion: "test", PollInterval: 5 * time.Millisecond,
		TurboURL: "http://ployd-build.ployd:8081", TurboKey: key,
	})
	f.queue("main", nil, 1, viteTree(t, "1"), false)
	f.queue("fork", ptr(9), 2, viteTree(t, "2"), true)
	f.tick()
	specs := f.runner.started()
	if len(specs) != 1 {
		t.Fatalf("specs %+v", specs)
	}
	e := specs[0].BuildEnv
	if e["TURBO_API"] != "http://ployd-build.ployd:8081" || e["TURBO_TEAM"] != f.team.ID ||
		e["TURBO_TOKEN"] != turbocache.Token(key, f.team.ID) {
		t.Fatalf("turbo env %v", e)
	}
}

// WP-24 acceptance: a push touching only package A does not rebuild the
// project of package B (here the project's root is apps/web), while a
// change to its workspace dependency or a watched path does.
func TestMonorepoRebuildsOnlyAffectedProject(t *testing.T) {
	f := newFx(t)
	tree := func(files map[string]string) []byte {
		base := map[string]string{
			"package.json":                `{"private":true,"workspaces":["apps/*","packages/*"]}`,
			"package-lock.json":           `{}`,
			"apps/web/package.json":       `{"name":"web","scripts":{"build":"vite build"},"dependencies":{"ui":"*"},"devDependencies":{"vite":"^7"}}`,
			"apps/web/src/main.js":        "web",
			"apps/web/ployd.toml":         "[build]\nwatch = [\"config/*\"]\n",
			"packages/ui/package.json":    `{"name":"ui"}`,
			"packages/ui/index.js":        "ui",
			"packages/other/package.json": `{"name":"other"}`,
			"packages/other/index.js":     "other",
			"config/a.json":               "a",
		}
		for k, v := range files {
			base[k] = v
		}
		return buildtest.TarGz(t, base)
	}
	if _, err := f.store.Pool.Exec(context.Background(), `UPDATE projects SET root_directory = 'apps/web' WHERE id = $1`, f.project.ID); err != nil {
		t.Fatal(err)
	}
	f.queue("main", nil, 1, tree(nil), false)
	f.tick()
	for i, c := range []struct {
		file    string
		rebuild bool
	}{
		{"packages/other/index.js", false}, // package B: not a dependency
		{"packages/ui/index.js", true},     // workspace dependency
		{"config/a.json", true},            // watched path
		{"README.md", false},
	} {
		before := len(f.runner.started())
		f.queue("main", nil, i+2, tree(map[string]string{c.file: "changed " + c.file}), false)
		f.tick()
		got := len(f.runner.started()) - before
		if (got == 1) != c.rebuild || got > 1 {
			t.Errorf("changing %s: %d pods, rebuild want %v", c.file, got, c.rebuild)
		}
	}
}

const (
	imageToml  = "[image]\nref = \"registry.example.com/acme/app:1.0\"\n[server]\nport = 8080\nhealth_path = \"/\"\n"
	imageDig   = "sha256:7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a"
	imageRepo  = "registry.example.com/acme/app"
	workerToml = "[worker]\ncommand = \"node queue.js\"\nreplicas = 2\n"
)

func imageFx(t *testing.T, allow ...string) (*fx, *int) {
	f := newFx(t)
	resolved := new(int)
	f.sched = scheduler.New(f.store, f.runner, f.src, f.src, f.objects, scheduler.Config{
		Owner: "127.0.0.1:0", PollInterval: 5 * time.Millisecond, MaxConcurrent: 4, BuilderVersion: "test",
		ImageRegistries: allow,
		ResolveImage: func(_ context.Context, r plan.ImageRef) (string, error) {
			*resolved++
			return imageDig, nil
		},
	})
	return f, resolved
}

// WP-29: an image project's "build" resolves the tag to a digest and
// publishes an image release, with no build pod and no registry of its own.
func TestImageBuildPublishesImageRelease(t *testing.T) {
	f, resolved := imageFx(t, "registry.example.com/acme")
	ctx := context.Background()
	b := f.queue("main", nil, 1, buildtest.TarGz(t, map[string]string{"ployd.toml": imageToml}), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" || len(f.runner.started()) != 0 || *resolved != 1 {
		t.Fatalf("build %+v pods %d resolved %d", j, len(f.runner.started()), *resolved)
	}
	rel, err := f.store.Releases.Get(ctx, *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Workload != "image" || rel.ImageRef == nil || *rel.ImageRef != imageRepo+"@"+imageDig || rel.Port != 8080 ||
		rel.HealthPath == nil || *rel.HealthPath != "/" {
		t.Fatalf("release %+v", rel)
	}
	if env, _ := f.store.Environments.Get(ctx, f.prod.ID); env.CurrentReleaseID == nil || *env.CurrentReleaseID != rel.ID {
		t.Fatal("environment does not point at the release")
	}
	// The same tag and digest again reuses the release.
	again := f.queue("main", nil, 2, buildtest.TarGz(t, map[string]string{"ployd.toml": imageToml}), false)
	f.tick()
	if a := f.job(again.ID); a.Status != "succeeded" || a.ReusedReleaseID == nil || *a.ReusedReleaseID != rel.ID {
		t.Fatalf("reuse %+v", a)
	}
}

func TestImageBuildRefusals(t *testing.T) {
	tree := func(toml string) []byte { return buildtest.TarGz(t, map[string]string{"ployd.toml": toml}) }
	for name, c := range map[string]struct {
		allow []string
		toml  string
		want  string
	}{
		"empty allowlist":  {nil, imageToml, "not allowed"},
		"other registry":   {[]string{"ghcr.io"}, imageToml, "registry.example.com is not allowed"},
		"other path":       {[]string{"registry.example.com/other"}, imageToml, "not allowed"},
		"unpinned latest":  {[]string{"registry.example.com"}, "[image]\nref = \"registry.example.com/acme/app:latest\"\n", "latest"},
		"no registry host": {[]string{"registry.example.com"}, "[image]\nref = \"app:1\"\n", "registry-host"},
	} {
		t.Run(name, func(t *testing.T) {
			f, resolved := imageFx(t, c.allow...)
			b := f.queue("main", nil, 1, tree(c.toml), false)
			f.tick()
			j := f.job(b.ID)
			if j.Status != "failed" || !strings.Contains(*j.FailureReason, c.want) || *resolved != 0 {
				t.Fatalf("build %+v resolved %d", j, *resolved)
			}
			if env, _ := f.store.Environments.Get(context.Background(), f.prod.ID); env.CurrentReleaseID != nil {
				t.Fatal("published a release for a refused image")
			}
		})
	}
}

// A digest-pinned ref is not resolved.
func TestImageBuildPinnedIsNotResolved(t *testing.T) {
	f, resolved := imageFx(t, "registry.example.com")
	pinned := "[image]\nref = \"registry.example.com/acme/app@" + imageDig + "\"\n"
	b := f.queue("main", nil, 1, buildtest.TarGz(t, map[string]string{"ployd.toml": pinned}), false)
	f.tick()
	if j := f.job(b.ID); j.Status != "succeeded" || *resolved != 0 {
		t.Fatalf("build %+v resolved %d", j, *resolved)
	}
}

// WP-29: a worker is built like a server (one pod, the pushed image) and
// publishes a worker release.
func TestWorkerBuildPublishesWorkerRelease(t *testing.T) {
	f := serverFx(t)
	ctx := context.Background()
	b := f.queue("main", nil, 1, buildtest.TarGz(t, map[string]string{
		"package.json": `{"scripts":{"start":"node queue.js"}}`, "package-lock.json": `{}`, "ployd.toml": workerToml}), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" || len(f.runner.started()) != 1 {
		t.Fatalf("build %+v", j)
	}
	rel, err := f.store.Releases.Get(ctx, *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Workload != "worker" || rel.ImageRef == nil || !strings.HasSuffix(*rel.ImageRef, "@"+testDigest) {
		t.Fatalf("release %+v", rel)
	}
	if w, _ := rel.ResolvedConfig["worker"].(map[string]any); w["replicas"] != float64(2) {
		t.Fatalf("resolved config %v", rel.ResolvedConfig["worker"])
	}
}

const (
	manifestsToml = "[manifests]\npath = \"k8s\"\n[manifests.expose]\nservice = \"web\"\nport = 80\n"
	webDeployment = "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  selector: {matchLabels: {app: web}}\n  template:\n    metadata: {labels: {app: web}}\n    spec:\n      containers: [{name: web, image: \"registry.example.com/web@sha256:00\"}]\n"
	webService    = "apiVersion: v1\nkind: Service\nmetadata: {name: web}\nspec:\n  selector: {app: web}\n  ports: [{port: 80}]\n"
)

func manifestsTree(t *testing.T, extra map[string]string) []byte {
	files := map[string]string{"ployd.toml": manifestsToml, "k8s/deployment.yaml": webDeployment, "k8s/service.yaml": webService}
	for k, v := range extra {
		files[k] = v
	}
	return buildtest.TarGz(t, files)
}

// WP-29: a manifests project's "build" renders the YAML into a bundle in
// object storage and publishes a manifests release, with no build pod.
func TestManifestsBuildPublishesBundle(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	b := f.queue("main", nil, 1, manifestsTree(t, nil), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" || len(f.runner.started()) != 0 {
		t.Fatalf("build %+v", j)
	}
	rel, err := f.store.Releases.Get(ctx, *j.ReleaseID)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := rel.ResolvedConfig["bundleKey"].(string)
	digest, _ := rel.ResolvedConfig["bundleDigest"].(string)
	if rel.Workload != "manifests" || key != bundle.Key(digest) || rel.ImageRef != nil {
		t.Fatalf("release %+v", rel)
	}
	data, err := f.objects.Get(ctx, key)
	if err != nil || bundle.Digest(data) != digest {
		t.Fatalf("stored bundle %v", err)
	}
	if objs, err := bundle.Decode(data); err != nil || len(objs) != 2 {
		t.Fatalf("bundle %v %v", objs, err)
	}
	if m, _ := rel.ResolvedConfig["manifests"].(map[string]any); m["digest"] != digest {
		t.Fatalf("plan %v", rel.ResolvedConfig["manifests"])
	}
	if env, _ := f.store.Environments.Get(ctx, f.prod.ID); env.CurrentReleaseID == nil || *env.CurrentReleaseID != rel.ID {
		t.Fatal("environment does not point at the release")
	}
	// The same source reuses the release; changed YAML is another bundle.
	again := f.queue("main", nil, 2, manifestsTree(t, nil), false)
	f.tick()
	if a := f.job(again.ID); a.Status != "succeeded" || a.ReusedReleaseID == nil || *a.ReusedReleaseID != rel.ID {
		t.Fatalf("reuse %+v", a)
	}
	other := f.queue("main", nil, 3, manifestsTree(t, map[string]string{"k8s/service.yaml": webService + "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: extra}\n"}), false)
	f.tick()
	if o := f.job(other.ID); o.Status != "succeeded" || o.ReusedReleaseID != nil {
		t.Fatalf("changed %+v", o)
	}
}

func TestManifestsBuildRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		branch string
		pr     *int
		files  map[string]string
		want   string
	}{
		"namespace escape": {"main", nil, map[string]string{"k8s/ns.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a, namespace: kube-system}\n"}, `team namespace "ployd-t-acme"`},
		"cluster-scoped":   {"main", nil, map[string]string{"k8s/crb.yaml": "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata: {name: a}\n"}, "not allowed"},
		"privileged":       {"main", nil, map[string]string{"k8s/deployment.yaml": strings.Replace(webDeployment, "{name: web, image", "{name: web, securityContext: {privileged: true}, image", 1)}, "privileged"},
		"expose missing":   {"main", nil, map[string]string{"ployd.toml": strings.Replace(manifestsToml, "port = 80", "port = 81", 1)}, "does not have"},
		"preview":          {"feature", ptr(7), nil, "production only"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFx(t)
			b := f.queue(c.branch, c.pr, 1, manifestsTree(t, c.files), false)
			f.tick()
			j := f.job(b.ID)
			if j.Status != "failed" || !strings.Contains(*j.FailureReason, c.want) {
				t.Fatalf("build %+v reason %v", j, j.FailureReason)
			}
			if env, _ := f.store.Environments.Get(context.Background(), f.prod.ID); env.CurrentReleaseID != nil {
				t.Fatal("published a release for a refused bundle")
			}
		})
	}
}

// WP-29: a helm project in the repository renders with no hooks; a chart
// reference needs its registry on the allowlist.
func TestHelmBuild(t *testing.T) {
	chart := map[string]string{
		"chart/Chart.yaml":          "apiVersion: v2\nname: web\nversion: 0.1.0\n",
		"chart/templates/cm.yaml":   "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: \"{{ .Release.Name }}-cfg\", namespace: \"{{ .Release.Namespace }}\"}\n",
		"chart/templates/hook.yaml": "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: h\n  annotations: {helm.sh/hook: pre-install}\n",
	}
	f := newFx(t)
	b := f.queue("main", nil, 1, buildtest.TarGz(t, mergeFiles(chart, map[string]string{"ployd.toml": "[helm]\nchart = \"chart\"\n"})), false)
	f.tick()
	j := f.job(b.ID)
	if j.Status != "succeeded" {
		t.Fatalf("build %+v %v", j, j.FailureReason)
	}
	rel, _ := f.store.Releases.Get(context.Background(), *j.ReleaseID)
	data, _ := f.objects.Get(context.Background(), rel.ResolvedConfig["bundleKey"].(string))
	objs, _ := bundle.Decode(data)
	if rel.Workload != "helm" || len(objs) != 1 || objs[0].GetName() != "web-cfg" || objs[0].GetNamespace() != "ployd-t-acme" {
		t.Fatalf("release %s objects %v", rel.Workload, objs)
	}
	if log, _ := f.sched.ReadLog(context.Background(), b.ID); log != nil {
		out, _ := io.ReadAll(log)
		if !strings.Contains(string(out), "Helm hooks are not run") {
			t.Fatalf("log %q", out)
		}
	}
	oci := f.queue("main", nil, 2, buildtest.TarGz(t, map[string]string{"ployd.toml": "[helm]\nchart = \"oci://charts.example.com/acme/web\"\nversion = \"1.0.0\"\n"}), false)
	f.tick()
	if o := f.job(oci.ID); o.Status != "failed" || !strings.Contains(*o.FailureReason, "ployd.chartRegistries") {
		t.Fatalf("build %+v %v", o, o.FailureReason)
	}
}

func mergeFiles(a, b map[string]string) map[string]string {
	for k, v := range b {
		a[k] = v
	}
	return a
}

func (f *fx) setQuota(q map[string]any) {
	f.t.Helper()
	f.team.Quota = q
	team, err := f.store.Teams.Update(context.Background(), f.team)
	if err != nil {
		f.t.Fatal(err)
	}
	f.team = team
}

func (f *fx) countEvents(typ string) (n int) {
	for _, e := range f.events() {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// WP-22: a team at its build-minute limit queues builds with a reason, they
// start once the limit is raised, and the 80% and 100% warnings are sent once.
func TestBuildMinuteLimitQueuesWithReasonThenStarts(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	used := f.queue("old", nil, 1, viteTree(t, "1"), false)
	if _, err := f.store.Pool.Exec(ctx, `UPDATE builds SET status = 'succeeded',
		started_at = now() - interval '3 minutes', finished_at = now() - interval '1 minute' WHERE id = $1`, used.ID); err != nil {
		t.Fatal(err)
	}
	f.setQuota(map[string]any{"buildMinutes": 2}) // 2 minutes used of 2
	b := f.queue("main", nil, 2, viteTree(t, "2"), false)
	f.tick()
	f.tick()
	j := f.job(b.ID)
	if j.Status != "queued" || j.QueueReason == nil || !strings.Contains(*j.QueueReason, "build-minute limit") {
		t.Fatalf("want queued with a build-minute reason, got %s %v", j.Status, j.QueueReason)
	}
	if n := len(f.runner.started()); n != 0 {
		t.Fatalf("%d builds started at the limit", n)
	}
	if got := f.countEvents("usage.warning"); got != 2 { // 80% and 100%, once each
		t.Fatalf("%d usage.warning events, want 2", got)
	}
	f.setQuota(map[string]any{"buildMinutes": 60})
	f.tick()
	j = f.job(b.ID)
	if j.Status == "queued" || j.QueueReason != nil {
		t.Fatalf("after raising the limit: %s %v", j.Status, j.QueueReason)
	}
}

// WP-22: the concurrent-build limit holds a team's other builds back.
func TestConcurrentBuildLimitQueues(t *testing.T) {
	f := newFx(t)
	f.setQuota(map[string]any{"concurrentBuilds": 1})
	f.runner.block = make(chan struct{})
	a := f.queue("a", nil, 1, viteTree(t, "1"), false)
	b := f.queue("b", nil, 2, viteTree(t, "2"), false)
	if n, err := f.sched.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("started %d, %v", n, err)
	}
	if j := f.job(b.ID); j.Status != "queued" || j.QueueReason == nil || !strings.Contains(*j.QueueReason, "concurrent build limit") {
		t.Fatalf("second build: %s %v", j.Status, j.QueueReason)
	}
	close(f.runner.block)
	f.sched.Wait()
	f.tick()
	if j := f.job(b.ID); j.Status == "queued" || f.job(a.ID).Status != "succeeded" {
		t.Fatalf("after the first finished: %s", j.Status)
	}
}
