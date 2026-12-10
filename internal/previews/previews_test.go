// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package previews_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/internal/previews"
	"github.com/thebluefowl/ployd/migrations"
)

type fixture struct {
	t       *testing.T
	ctx     context.Context
	store   *db.Store
	project db.Project
	n       int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := dbtest.NewDatabase(t)
	ctx := context.Background()
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	keys, err := envelope.NewStaticKeys("k1", map[string][]byte{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, url, envelope.NewLocal(keys))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	team, err := store.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Projects.Create(ctx, db.NewProject(team.ID, "web", "Web", "acme", "web", 1, "main"))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, ctx: ctx, store: store, project: p}
}

// preview creates a preview of PR n serving a release of workload, awake
// (as a first deploy leaves it) and running, through AdmitDeploy as
// ployd-build does when it publishes.
func (f *fixture) preview(workload string, set previews.Settings) db.Environment {
	f.t.Helper()
	f.n++
	n := f.n
	var env db.Environment
	err := f.store.WithTx(f.ctx, func(rp *db.Repos) error {
		var err error
		env, _, err = previews.Ensure(f.ctx, rp, f.project, "preview.test",
			previews.Ref{PR: &n, Branch: fmt.Sprintf("feat-%d", n), SHA: strings.Repeat("a", 40)}, time.Now())
		if err != nil {
			return err
		}
		rel, err := rp.Releases.Create(f.ctx, db.Release{EnvironmentID: env.ID, Source: "deploy", Workload: workload})
		if err != nil {
			return err
		}
		if err := rp.Environments.SetCurrentRelease(f.ctx, env.ID, rel.ID); err != nil {
			return err
		}
		return previews.AdmitDeploy(f.ctx, rp.DB(), env.ID, set)
	})
	if err != nil {
		f.t.Fatal(err)
	}
	// The operator marks a preview that came up running.
	f.exec(`UPDATE environments SET state = 'running', deployed_at = now() WHERE id = $1 AND NOT asleep`, env.ID)
	env, _ = f.store.Environments.Get(f.ctx, env.ID)
	return env
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.store.Pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) awake() int {
	f.t.Helper()
	n, err := previews.Awake(f.ctx, f.store.Pool, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.store.Pool.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) env(id string) db.Environment {
	f.t.Helper()
	e, err := f.store.Environments.Get(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return e
}

// Acceptance (cap): twelve server-app previews never run more than ten
// awake; with sleep_lru each new one puts the least recently used idle one
// to sleep; SPA previews never count.
func TestCapSleepLRU(t *testing.T) {
	f := newFixture(t)
	set := previews.Settings{Max: 10, IdleMinutes: 15, WhenFull: previews.WhenFullSleepLRU}
	var envs []db.Environment
	for i := range 12 {
		envs = append(envs, f.preview("node-server", set))
		if n := f.awake(); n > 10 {
			t.Fatalf("after %d previews %d are awake", i+1, n)
		}
		// Each one served a request a little later than the one before.
		f.exec(`UPDATE environments SET last_request_at = now() - make_interval(mins => $2) WHERE id = $1`,
			envs[i].ID, 60-i)
	}
	if n := f.awake(); n != 10 {
		t.Fatalf("%d awake, want 10", n)
	}
	// The two least recently used were evicted, with preview.slept.
	for _, e := range envs[:2] {
		if !f.env(e.ID).Asleep {
			t.Fatalf("%s should have been evicted", e.Hostname)
		}
	}
	if n := f.count(`SELECT count(*) FROM events WHERE type = 'preview.slept' AND data->>'reason' = 'evicted'`); n != 2 {
		t.Fatalf("%d eviction events", n)
	}
	// SPA previews do not count and are never put to sleep for the cap.
	for range 3 {
		spa := f.preview("spa", set)
		if f.env(spa.ID).Asleep {
			t.Fatal("an SPA preview was put to sleep")
		}
	}
	if n := f.awake(); n != 10 {
		t.Fatalf("SPA previews counted: %d", n)
	}
	// Waking a sleeping one evicts the now least recently used (envs[2]).
	res, err := previews.Wake(f.ctx, f.store, envs[0].ID, set)
	if err != nil || res.Outcome != previews.Waking || res.Evicted != envs[2].ID {
		t.Fatalf("wake: %+v %v", res, err)
	}
	if n := f.awake(); n != 10 {
		t.Fatalf("%d awake after the wake", n)
	}
	// A preview with an open connection or a recent request is never
	// evicted: with every awake one busy, a wake is queued.
	f.exec(`UPDATE environments SET open_connections = 1 WHERE kind = 'preview' AND NOT asleep`)
	res, err = previews.Wake(f.ctx, f.store, envs[1].ID, set)
	if err != nil || res.Outcome != previews.Queued {
		t.Fatalf("wake with everyone busy: %+v %v", res, err)
	}
	if e := f.env(envs[1].ID); e.State != "queued" || e.QueuedAt == nil {
		t.Fatalf("queued preview: %+v", e)
	}
	// Deleting one frees a slot for the queued one.
	err = f.store.WithTx(f.ctx, func(rp *db.Repos) error {
		_, err := previews.Delete(f.ctx, rp.DB(), envs[5].ID, "pr_closed", db.EventActor{Type: "github"}, set)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if e := f.env(envs[1].ID); e.Asleep || e.State != "waking" || e.QueuedAt != nil {
		t.Fatalf("queued preview after a slot freed: %+v", e)
	}
	if n := f.awake(); n != 10 {
		t.Fatalf("%d awake after delete + dequeue", n)
	}
}

// Queue mode never evicts: a wake beyond the cap is queued, and a new
// deploy beyond it starts asleep.
func TestCapQueue(t *testing.T) {
	f := newFixture(t)
	set := previews.Settings{Max: 2, WhenFull: previews.WhenFullQueue}
	a, b := f.preview("node-server", set), f.preview("node-server", set)
	c := f.preview("node-server", set)
	if !f.env(c.ID).Asleep || f.env(a.ID).Asleep || f.env(b.ID).Asleep {
		t.Fatal("the third deploy should start asleep, the first two stay")
	}
	res, err := previews.Wake(f.ctx, f.store, c.ID, set)
	if err != nil || res.Outcome != previews.Queued {
		t.Fatalf("wake in queue mode: %+v %v", res, err)
	}
	// A sweep finds nothing to wake while full; once a is idle long
	// enough it sleeps and c is woken.
	f.exec(`UPDATE environments SET deployed_at = now() - interval '1 hour', created_at = now() - interval '1 hour', last_request_at = now() - interval '20 minutes'
		WHERE id = $1`, a.ID)
	f.exec(`UPDATE environments SET last_request_at = now() WHERE id = $1`, b.ID)
	sw, err := previews.Sweep(f.ctx, f.store, previews.Settings{Max: 2, IdleMinutes: 15, WhenFull: previews.WhenFullQueue}, time.Now())
	if err != nil || len(sw.Slept) != 1 || sw.Slept[0] != a.ID {
		t.Fatalf("sweep: %+v %v", sw, err)
	}
	if e := f.env(c.ID); e.Asleep || e.State != "waking" {
		t.Fatalf("queued preview not woken: %+v", e)
	}
	var idle int
	if err := f.store.Pool.QueryRow(f.ctx, `SELECT (data->>'idleSeconds')::int FROM events WHERE type = 'preview.slept'
		AND environment_id = $1`, a.ID).Scan(&idle); err != nil || idle < 15*60 {
		t.Fatalf("idleSeconds %d %v", idle, err)
	}
}

// Idle sleep follows the edge's traffic: requests and open connections
// keep a preview awake; delete after 14 days without a push.
func TestTrafficIdleAndInactive(t *testing.T) {
	f := newFixture(t)
	set := previews.DefaultSettings()
	a := f.preview("node-server", set)
	old := time.Now().Add(-time.Hour)
	f.exec(`UPDATE environments SET deployed_at = $2, created_at = $2 WHERE id = $1`, a.ID, old)
	// A request now (one edge replica's report).
	if err := previews.RecordTraffic(f.ctx, f.store.Pool, time.Now(), []previews.Traffic{{EnvironmentID: a.ID, Requests: 3}}); err != nil {
		t.Fatal(err)
	}
	if sw, _ := previews.Sweep(f.ctx, f.store, set, time.Now()); len(sw.Slept) != 0 {
		t.Fatal("slept despite a request")
	}
	// Twenty minutes later with an open connection: still awake.
	later := time.Now().Add(20 * time.Minute)
	if err := previews.RecordTraffic(f.ctx, f.store.Pool, time.Now(), []previews.Traffic{{EnvironmentID: a.ID, OpenConnections: 1}}); err != nil {
		t.Fatal(err)
	}
	if sw, _ := previews.Sweep(f.ctx, f.store, set, later.Add(20*time.Minute)); len(sw.Slept) != 0 {
		t.Fatal("slept with an open connection")
	}
	if err := previews.RecordTraffic(f.ctx, f.store.Pool, time.Now(), []previews.Traffic{{EnvironmentID: a.ID}}); err != nil {
		t.Fatal(err)
	}
	if sw, _ := previews.Sweep(f.ctx, f.store, set, later.Add(20*time.Minute)); len(sw.Slept) != 1 {
		t.Fatal("not slept after 15 idle minutes")
	}
	// 14 days without a push: deleted.
	f.exec(`UPDATE environments SET last_push_at = now() - interval '15 days' WHERE id = $1`, a.ID)
	sw, err := previews.Sweep(f.ctx, f.store, set, time.Now())
	if err != nil || len(sw.Deleted) != 1 {
		t.Fatalf("inactive sweep: %+v %v", sw, err)
	}
	if e := f.env(a.ID); e.State != "deleted" {
		t.Fatalf("state %s", e.State)
	}
	if n := f.count(`SELECT count(*) FROM events WHERE type = 'preview.deleted' AND data->>'reason' = 'inactive'`); n != 1 {
		t.Fatal("no preview.deleted inactive")
	}
}

// A preview reopened after deletion comes back on the same hostname.
func TestEnsureHostnamesAndRevive(t *testing.T) {
	f := newFixture(t)
	n := 42
	ensure := func(ref previews.Ref) (db.Environment, bool) {
		var e db.Environment
		var created bool
		if err := f.store.WithTx(f.ctx, func(rp *db.Repos) error {
			var err error
			e, created, err = previews.Ensure(f.ctx, rp, f.project, "preview.test", ref, time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return e, created
	}
	e, created := ensure(previews.Ref{PR: &n, Branch: "feat/x", SHA: strings.Repeat("b", 40)})
	if !created || e.Hostname != "web-pr-42.preview.test" {
		t.Fatalf("pr preview: %v %s", created, e.Hostname)
	}
	if _, again := ensure(previews.Ref{PR: &n, Branch: "feat/x", SHA: strings.Repeat("c", 40)}); again {
		t.Fatal("a second push created another preview")
	}
	b, _ := ensure(previews.Ref{Branch: "Feature/New_UI"})
	if b.Hostname != "web-feature-new-ui.preview.test" {
		t.Fatalf("branch hostname %s", b.Hostname)
	}
	if err := f.store.WithTx(f.ctx, func(rp *db.Repos) error {
		_, err := previews.Delete(f.ctx, rp.DB(), e.ID, "pr_closed", db.EventActor{Type: "github"}, previews.DefaultSettings())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	back, created := ensure(previews.Ref{PR: &n, Branch: "feat/x", SHA: strings.Repeat("d", 40)})
	if !created || back.ID != e.ID || back.State != "building" || back.Hostname != e.Hostname {
		t.Fatalf("revived: %v %+v", created, back)
	}
	if n := f.count(`SELECT count(*) FROM events WHERE type = 'preview.created'`); n != 3 {
		t.Fatalf("%d preview.created", n)
	}
	long := previews.BranchHostname(strings.Repeat("p", 40), strings.Repeat("very-long-branch-", 5), "d.test")
	if l := strings.Index(long, "."); l > 63 {
		t.Fatalf("label too long: %s", long)
	}
}

// Tokens are signed as ployd-edge verifies them, one hostname each.
func TestSigner(t *testing.T) {
	f := newFixture(t)
	s1, err := previews.LoadSigner(f.ctx, f.store)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := previews.LoadSigner(f.ctx, f.store)
	if err != nil {
		t.Fatal(err)
	}
	if string(s1.AccessKey().GetPublicKey()) != string(s2.AccessKey().GetPublicKey()) || s1.AccessKey().GetKeyId() != db.PreviewKeyID {
		t.Fatal("the key is not kept")
	}
	tok := s1.Token("Web-PR-1.preview.test", "team_x", time.Now().Add(time.Hour))
	if h, team, err := s2.Verify(tok, time.Now()); err != nil || h != "web-pr-1.preview.test" || team != "team_x" {
		t.Fatalf("verify: %s %s %v", h, team, err)
	}
	if _, _, err := s2.Verify(tok, time.Now().Add(2*time.Hour)); err == nil {
		t.Fatal("expired token accepted")
	}
	bad := tok[:len(tok)-2] + "AA"
	if _, _, err := s2.Verify(bad, time.Now()); err == nil {
		t.Fatal("forged token accepted")
	}
}

// A wake changes a preview's state without writing an event (waking,
// queued); it still announces it on the events channel, so the edge
// control server rebuilds its route map at once rather than at its next
// resync and ployd-edge stops holding requests promptly.
func TestWakeNotifiesTheEdge(t *testing.T) {
	f := newFixture(t)
	set := previews.Settings{Max: 1, IdleMinutes: 15, WhenFull: previews.WhenFullQueue}
	a := f.preview("node-server", set)
	b := f.preview("node-server", set) // beyond the cap: starts asleep
	if !f.env(b.ID).Asleep {
		t.Fatal("the second preview should start asleep")
	}
	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	defer cancel()
	ready := make(chan struct{})
	got := make(chan string, 16)
	go func() {
		_ = f.store.ListenEvents(ctx, func() { close(ready) }, func(id string) error {
			got <- id
			return nil
		})
	}()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("listener not ready")
	}
	expect := func(what string) {
		t.Helper()
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("no NOTIFY after %s", what)
		}
		for len(got) > 0 { // drain extra notifications of the same change
			<-got
		}
	}
	// Queued: the cap is full.
	if res, err := previews.Wake(f.ctx, f.store, b.ID, set); err != nil || res.Outcome != previews.Queued {
		t.Fatalf("wake: %+v %v", res, err)
	}
	expect("queued")
	// Waking: room made by putting the first one to sleep by hand.
	f.exec(`UPDATE environments SET asleep = true, state = 'sleeping' WHERE id = $1`, a.ID)
	for len(got) > 0 {
		<-got
	}
	if res, err := previews.Wake(f.ctx, f.store, b.ID, set); err != nil || res.Outcome != previews.Waking {
		t.Fatalf("wake: %+v %v", res, err)
	}
	expect("waking")
}
