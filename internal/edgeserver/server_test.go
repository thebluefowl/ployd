// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeserver_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
	"github.com/thebluefowl/ployd/internal/edgeserver"
	"github.com/thebluefowl/ployd/migrations"
)

const token = "edge-test-token-0123456789"

func compile(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	b, err := contracts.FS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AddResource(name, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validate(t *testing.T, s *jsonschema.Schema, b []byte) {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(v); err != nil {
		t.Fatalf("does not validate: %v\n%s", err, b)
	}
}

type fixture struct {
	store   *db.Store
	team    db.Team
	project db.Project
	env     db.Environment
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := dbtest.NewDatabase(t)
	ctx := context.Background()
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	f := &fixture{store: store}
	f.team, err = store.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"})
	if err != nil {
		t.Fatal(err)
	}
	f.project, err = store.Projects.Create(ctx, db.NewProject(f.team.ID, "web", "Web", "acme", "web", 1, "main"))
	if err != nil {
		t.Fatal(err)
	}
	f.env, err = store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "production",
		Hostname: "web.apps.test"})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// deploy is what ployd-build and the operator do on success, in one tx:
// a release, the pointer swap and the deploy.succeeded event.
func (f *fixture) deploy(t *testing.T, rel db.Release) db.Release {
	t.Helper()
	ctx := context.Background()
	var out db.Release
	err := f.store.WithTx(ctx, func(r *db.Repos) error {
		rel.EnvironmentID = f.env.ID
		if rel.Source == "" {
			rel.Source = "deploy"
		}
		rel.Workload = "spa"
		var err error
		if out, err = r.Releases.Create(ctx, rel); err != nil {
			return err
		}
		if err := r.Environments.SetCurrentRelease(ctx, f.env.ID, out.ID); err != nil {
			return err
		}
		_, err = r.Events.Insert(ctx, db.Event{Type: "deploy.succeeded", TeamID: f.team.ID,
			ProjectID: &f.project.ID, EnvironmentID: &f.env.ID, Actor: db.EventActor{Type: "system"},
			Data: map[string]any{"releaseId": out.ID, "url": "https://web.apps.test/", "source": out.Source}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// startServer runs the edge server over bufconn and returns a dialer.
func startServer(t *testing.T, f *fixture, objs edgeserver.ObjectStore) (*edgeserver.Server, func() *grpc.ClientConn) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv := edgeserver.New(edgeserver.Config{Store: f.store, Token: token, Objects: objs, Resync: time.Hour})
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Run(ctx) }()
	lis := bufconn.Listen(1 << 20)
	g := edgeserver.NewGRPCServer()
	srv.Register(g)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(func() { g.Stop(); cancel(); <-done })
	deadline := time.Now().Add(5 * time.Second)
	for !srv.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("route map never loaded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	dial := func() *grpc.ClientConn {
		cc, err := grpc.NewClient("passthrough:///bufnet",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cc.Close() })
		return cc
	}
	return srv, dial
}

func open(t *testing.T, cc *grpc.ClientConn, tok, replica string) edgev1.EdgeControlService_SessionClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok)
	st, err := edgev1.NewEdgeControlServiceClient(cc).Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Send(&edgev1.SessionRequest{Msg: &edgev1.SessionRequest_Hello{Hello: &edgev1.Hello{ReplicaId: replica}}}); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err) // EOF: the server already ended the stream; Recv returns why
	}
	return st
}

// TestSnapshotThenPointerSwap: a new stream gets a full RouteSnapshot; a
// pointer swap reaches every connected replica within 1 s.
func TestSnapshotThenPointerSwap(t *testing.T) {
	f := newFixture(t)
	r1 := f.deploy(t, db.Release{})
	mem := edgeserver.NewMemory()
	_, dial := startServer(t, f, mem)

	const replicas = 5
	streams := make([]edgev1.EdgeControlService_SessionClient, replicas)
	for i := range streams {
		streams[i] = open(t, dial(), token, fmt.Sprintf("edge-%d", i))
		m, err := streams[i].Recv()
		if err != nil {
			t.Fatal(err)
		}
		snap := m.GetSnapshot()
		if snap == nil || snap.GetRevision() == 0 || len(snap.GetRoutes()) != 1 {
			t.Fatalf("replica %d: want a snapshot with one route, got %v", i, m)
		}
		r := snap.GetRoutes()[0]
		if r.GetHostname() != "web.apps.test" || r.GetSpa().GetManifestKey() != "manifests/"+r1.ID+".json" ||
			r.GetKind() != edgev1.EnvironmentKind_ENVIRONMENT_KIND_PRODUCTION || r.GetTeamId() != f.team.ID ||
			r.GetProtection().GetEnabled() || snap.GetSettings().GetWakeTimeoutSeconds() != 30 {
			t.Fatalf("replica %d: bad route %v", i, r)
		}
	}

	start := time.Now()
	r2 := f.deploy(t, db.Release{})
	var wg sync.WaitGroup
	errs := make(chan error, replicas)
	for i, st := range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				m, err := st.Recv()
				if err != nil {
					errs <- fmt.Errorf("replica %d: %w", i, err)
					return
				}
				up := m.GetUpdate()
				if up == nil {
					continue
				}
				el := time.Since(start)
				if up.GetHostname() != "web.apps.test" || up.GetRoute().GetReleaseId() != r2.ID {
					errs <- fmt.Errorf("replica %d: unexpected update %v", i, up)
					return
				}
				if prev := up.GetRoute().GetSpa().GetPreviousManifestKeys(); len(prev) != 1 || prev[0] != "manifests/"+r1.ID+".json" {
					errs <- fmt.Errorf("replica %d: previous manifests %v", i, prev)
					return
				}
				if el >= time.Second {
					errs <- fmt.Errorf("replica %d: update after %v, want < 1s", i, el)
				}
				t.Logf("replica %d got the swap in %v", i, el)
				return
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// routes/current.json follows the change and validates.
	schema := compile(t, contracts.RoutesSchema)
	deadline := time.Now().Add(2 * time.Second)
	for {
		b, ok := mem.Get(edgeserver.RoutesKey)
		if ok && strings.Contains(string(b), r2.ID) {
			validate(t, schema, b)
			var snap edgev1.RouteSnapshot
			if err := protojson.Unmarshal(b, &snap); err != nil {
				t.Fatalf("routes/current.json is not a RouteSnapshot: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("routes/current.json never showed %s: %s", r2.ID, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if mem.Puts() < 2 {
		t.Errorf("routes/current.json written %d times, want one per change", mem.Puts())
	}
}

func TestRejectsBadToken(t *testing.T) {
	f := newFixture(t)
	_, dial := startServer(t, f, nil)
	for _, tok := range []string{"wrong", ""} {
		st := open(t, dial(), tok, "edge-x")
		_, err := st.Recv()
		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("token %q: got %v, want Unauthenticated", tok, err)
		}
	}
}

func TestRemovalAndEmptyMapWritten(t *testing.T) {
	f := newFixture(t)
	mem := edgeserver.NewMemory()
	_, dial := startServer(t, f, mem)
	schema := compile(t, contracts.RoutesSchema)
	b, ok := mem.Get(edgeserver.RoutesKey)
	if !ok {
		t.Fatal("routes/current.json not written on start")
	}
	validate(t, schema, b)

	st := open(t, dial(), token, "edge-0")
	if m, err := st.Recv(); err != nil || m.GetSnapshot() == nil || len(m.GetSnapshot().GetRoutes()) != 0 {
		t.Fatalf("want an empty snapshot, got %v %v", m, err)
	}
	rel := f.deploy(t, db.Release{})
	up := recvUpdate(t, st)
	if up.GetRemoved() || up.GetRoute().GetReleaseId() != rel.ID {
		t.Fatalf("want the new route, got %v", up)
	}
	ctx := context.Background()
	err := f.store.WithTx(ctx, func(r *db.Repos) error {
		if err := r.Environments.SetState(ctx, f.env.ID, "deleted"); err != nil {
			return err
		}
		_, err := r.Events.Insert(ctx, db.Event{Type: "preview.deleted", TeamID: f.team.ID, ProjectID: &f.project.ID,
			EnvironmentID: &f.env.ID, Actor: db.EventActor{Type: "system"}, Data: map[string]any{}})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	up2 := recvUpdate(t, st)
	if !up2.GetRemoved() || up2.GetHostname() != "web.apps.test" || up2.GetRevision() <= up.GetRevision() {
		t.Fatalf("want a removal with a higher revision, got %v", up2)
	}
}

func recvUpdate(t *testing.T, st edgev1.EdgeControlService_SessionClient) *edgev1.RouteUpdate {
	t.Helper()
	for {
		m, err := st.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if u := m.GetUpdate(); u != nil {
			return u
		}
	}
}

// A rollback release serves the manifest of the release it reuses; a
// verified custom domain with its certificate issued routes like the
// environment's own hostname (WP-17: verified but no certificate yet does
// not).
func TestLoadRoutesRollbackAndDomains(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r1 := f.deploy(t, db.Release{})
	r2 := f.deploy(t, db.Release{})
	r3 := f.deploy(t, db.Release{Source: "rollback", RolledBackFrom: &r1.ID})
	if _, err := f.store.Pool.Exec(ctx, `INSERT INTO domains (id, project_id, environment_id, hostname, verification_state, tls_state, ownership_value)
		VALUES ($1, $2, $3, 'www.acme.test', 'verified', 'issued', 'x'), ($4, $2, $3, 'pending.acme.test', 'pending_dns', 'pending', 'y'),
		($5, $2, $3, 'nocert.acme.test', 'verified', 'pending', 'z')`,
		db.NewID(db.PrefixDomain), f.project.ID, f.env.ID, db.NewID(db.PrefixDomain), db.NewID(db.PrefixDomain)); err != nil {
		t.Fatal(err)
	}
	routes, err := edgeserver.LoadRoutes(ctx, f.store.Pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes["www.acme.test"] == nil || routes["pending.acme.test"] != nil || routes["nocert.acme.test"] != nil {
		t.Fatalf("routes: %v", routes)
	}
	r := routes["web.apps.test"]
	if r.GetReleaseId() != r3.ID || r.GetSpa().GetManifestKey() != "manifests/"+r1.ID+".json" {
		t.Fatalf("rollback route: %v", r)
	}
	if prev := r.GetSpa().GetPreviousManifestKeys(); len(prev) != 1 || prev[0] != "manifests/"+r2.ID+".json" {
		t.Fatalf("previous manifests %v", prev)
	}
}

// WP-15: a node-server release with a static manifest (Next.js) is in the
// route map as a server target whose static mounts are /_next/static/ and
// the public files the build listed; one without is not; an SPA after it
// replaces it.
func TestLoadRoutesNodeServerStatic(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	img := "reg/acme/web@sha256:" + strings.Repeat("a", 64)
	create := func(key *string) db.Release {
		var out db.Release
		if err := f.store.WithTx(ctx, func(r *db.Repos) error {
			to := int32(120)
			var err error
			out, err = r.Releases.Create(ctx, db.Release{EnvironmentID: f.env.ID, Source: "deploy", Workload: "node-server",
				ImageRef: &img, StaticManifestKey: key, RouteTimeoutSeconds: &to,
				ResolvedConfig: map[string]any{"staticPaths": []any{"/favicon.ico", "/robots.txt"}}})
			if err != nil {
				return err
			}
			return r.Environments.SetCurrentRelease(ctx, f.env.ID, out.ID)
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	plain := create(nil)
	routes, err := edgeserver.LoadRoutes(ctx, f.store.Pool)
	if err != nil || len(routes) != 0 {
		t.Fatalf("a node-server release without static files: %v %v", routes, err)
	}
	_ = plain
	key := "manifests/rel_static.json"
	rel := create(&key)
	routes, err = edgeserver.LoadRoutes(ctx, f.store.Pool)
	if err != nil {
		t.Fatal(err)
	}
	r := routes["web.apps.test"]
	srv := r.GetServer()
	if r == nil || r.GetReleaseId() != rel.ID || srv == nil || srv.GetRouteTimeoutSeconds() != 120 ||
		srv.GetServiceHost() != strings.ReplaceAll(f.env.ID, "_", "-")+"."+f.team.Namespace+".svc.cluster.local" ||
		srv.GetState() != edgev1.ServerState_SERVER_STATE_RUNNING || r.GetProtection() != nil {
		t.Fatalf("route %v", r)
	}
	var mounts []string
	for _, m := range srv.GetStaticMounts() {
		if m.GetManifestKey() != key {
			t.Fatalf("mount %v", m)
		}
		mounts = append(mounts, m.GetPathPrefix())
	}
	if strings.Join(mounts, ",") != "/_next/static/,/favicon.ico,/robots.txt" {
		t.Fatalf("mounts %v", mounts)
	}
	snap, err := edgeserver.SnapshotJSON(&edgev1.RouteSnapshot{Routes: []*edgev1.Route{r}})
	if err != nil || !strings.Contains(string(snap), `"staticMounts"`) {
		t.Fatalf("snapshot %s %v", snap, err)
	}
	spa := f.deploy(t, db.Release{})
	if routes, _ := edgeserver.LoadRoutes(ctx, f.store.Pool); routes["web.apps.test"].GetSpa() == nil ||
		routes["web.apps.test"].GetReleaseId() != spa.ID {
		t.Fatalf("spa after server: %v", routes)
	}
}

// WP-14: every node-server PREVIEW is in the route map, static manifest or
// not, with its Service, its state for the wake proxy and the project's
// preview protection; a production one without static files stays out
// (the Gateway sends it straight to its Service).
func TestLoadRoutesNodeServerPreview(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	branch := "feat"
	prev, err := f.store.Environments.Create(ctx, db.Environment{ProjectID: f.project.ID, Kind: "preview",
		RefBranch: &branch, Hostname: "web-feat.preview.test"})
	if err != nil {
		t.Fatal(err)
	}
	img := "reg/acme/web@sha256:" + strings.Repeat("b", 64)
	for _, env := range []string{f.env.ID, prev.ID} {
		if err := f.store.WithTx(ctx, func(r *db.Repos) error {
			rel, err := r.Releases.Create(ctx, db.Release{EnvironmentID: env, Source: "deploy", Workload: "node-server",
				ImageRef: &img})
			if err != nil {
				return err
			}
			return r.Environments.SetCurrentRelease(ctx, env, rel.ID)
		}); err != nil {
			t.Fatal(err)
		}
	}
	set := func(state string, asleep, protect bool) *edgev1.Route {
		t.Helper()
		if _, err := f.store.Pool.Exec(ctx, `UPDATE environments SET state = $2, asleep = $3 WHERE id = $1`,
			prev.ID, state, asleep); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Pool.Exec(ctx, `UPDATE projects SET protect_previews = $2 WHERE id = $1`,
			f.project.ID, protect); err != nil {
			t.Fatal(err)
		}
		routes, err := edgeserver.LoadRoutes(ctx, f.store.Pool)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := routes["web.apps.test"]; ok {
			t.Fatalf("production node-server without static files is routed by the edge: %v", routes)
		}
		return routes["web-feat.preview.test"]
	}
	r := set("sleeping", true, true)
	srv := r.GetServer()
	if r == nil || srv == nil || r.GetKind() != edgev1.EnvironmentKind_ENVIRONMENT_KIND_PREVIEW ||
		r.GetEnvironmentId() != prev.ID ||
		srv.GetServiceHost() != strings.ReplaceAll(prev.ID, "_", "-")+"."+f.team.Namespace+".svc.cluster.local" ||
		srv.GetServicePort() != 80 || len(srv.GetStaticMounts()) != 0 ||
		srv.GetState() != edgev1.ServerState_SERVER_STATE_SLEEPING ||
		!r.GetProtection().GetEnabled() || r.GetProtection().GetTeamId() != f.team.ID {
		t.Fatalf("sleeping preview route %v", r)
	}
	for _, c := range []struct {
		state   string
		asleep  bool
		protect bool
		want    edgev1.ServerState
	}{
		{"waking", false, true, edgev1.ServerState_SERVER_STATE_WAKING},
		{"running", false, false, edgev1.ServerState_SERVER_STATE_RUNNING},
		{"queued", true, true, edgev1.ServerState_SERVER_STATE_QUEUED},
		{"running", true, true, edgev1.ServerState_SERVER_STATE_SLEEPING},
	} {
		r := set(c.state, c.asleep, c.protect)
		if got := r.GetServer().GetState(); got != c.want {
			t.Fatalf("%s asleep=%v: state %v, want %v", c.state, c.asleep, got, c.want)
		}
		if r.GetProtection().GetEnabled() != c.protect {
			t.Fatalf("%s: protection %v", c.state, r.GetProtection())
		}
	}
	if edgeserver.ServerState("production", "sleeping", true) != edgev1.ServerState_SERVER_STATE_RUNNING {
		t.Fatal("a production server app is always RUNNING")
	}
}
