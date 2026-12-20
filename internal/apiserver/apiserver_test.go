// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"bytes"
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
)

// signedIn signs login (a member of acme) in and returns their browser.
func (e *env) signedIn(login string) *client {
	e.t.Helper()
	e.gh.AddUser(fakegh.User{Login: login, Email: login + "@acme.test", Orgs: []string{"acme"}})
	c := e.browser()
	if loc := c.signIn(login, "/"); loc != "/" {
		e.t.Fatalf("sign-in of %s redirected to %q", login, loc)
	}
	return c
}

func defaultTeam(t *testing.T, c *client) apiv1.Team {
	t.Helper()
	var me apiv1.Me
	if code, b := c.do("GET", "/me", nil, &me); code != http.StatusOK {
		t.Fatalf("GET /me: %d %s", code, b)
	}
	if len(me.Memberships) != 1 {
		t.Fatalf("memberships: %+v", me.Memberships)
	}
	return me.Memberships[0].Team
}

func (e *env) createProject(c *client, teamID string, repo *fakegh.Repo, inst *fakegh.Installation) apiv1.Project {
	e.t.Helper()
	var p apiv1.Project
	code, b := c.do("POST", "/teams/"+teamID+"/projects", apiv1.ProjectCreate{Name: repo.Name,
		Repo: apiv1.Repo{Owner: repo.Owner, Name: repo.Name, InstallationId: inst.ID}}, &p)
	if code != http.StatusCreated {
		e.t.Fatalf("create project: %d %s", code, b)
	}
	return p
}

// Acceptance: sign-in is refused for a GitHub account outside the allowed
// organisations.
func TestSignInRefusedOutsideAllowedOrgs(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	e.gh.AddUser(fakegh.User{Login: "mallory", Email: "m@evil.test", Orgs: []string{"evil"}})
	e.gh.AddUser(fakegh.User{Login: "nobody", Email: "n@x.test"})
	for _, login := range []string{"mallory", "nobody"} {
		c := e.browser()
		if loc := c.signIn(login, "/projects"); loc != "/login?error=not_allowed" {
			t.Fatalf("%s: redirected to %q, want the refusal", login, loc)
		}
		if code, b := c.do("GET", "/me", nil, nil); code != http.StatusUnauthorized {
			t.Fatalf("%s: GET /me after a refused sign-in: %d %s", login, code, b)
		}
	}
	if n := e.count(`SELECT count(*) FROM users`); n != 0 {
		t.Fatalf("refused sign-ins created %d users", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'auth.sign_in_refused'`); n != 2 {
		t.Fatalf("refusals audited: %d", n)
	}

	// An org member gets in, back to where they were going, as Owner of the
	// default team (first member); the next one as Developer.
	e.gh.AddUser(fakegh.User{Login: "alice", Email: "alice@acme.test", Orgs: []string{"Acme"}})
	alice := e.browser()
	if loc := alice.signIn("alice", "/projects/x"); loc != "/projects/x" {
		t.Fatalf("alice redirected to %q", loc)
	}
	var me apiv1.Me
	if code, b := alice.do("GET", "/me", nil, &me); code != http.StatusOK {
		t.Fatalf("GET /me: %d %s", code, b)
	}
	if me.User.GithubLogin == nil || *me.User.GithubLogin != "alice" || len(me.Memberships) != 1 ||
		*me.Memberships[0].RoleName != "Owner" || me.Memberships[0].Team.Slug != "default" || me.PlatformAdmin {
		t.Fatalf("me: %+v", me)
	}
	bob := e.signedIn("bob")
	var bme apiv1.Me
	bob.do("GET", "/me", nil, &bme)
	if *bme.Memberships[0].RoleName != "Developer" {
		t.Fatalf("second member role %q", *bme.Memberships[0].RoleName)
	}

	// A platform admin may sign in without any rule, and an unsafe
	// redirect is replaced by "/".
	e.gh.AddUser(fakegh.User{Login: "root"})
	root := e.browser()
	if loc := root.signIn("root", "https://evil.test/"); loc != "/" {
		t.Fatalf("root redirected to %q", loc)
	}
	var rme apiv1.Me
	root.do("GET", "/me", nil, &rme)
	if !rme.PlatformAdmin {
		t.Fatal("root is not a platform admin")
	}

	// Logout ends the session.
	if code, _ := alice.do("POST", "/auth/logout", nil, nil); code != http.StatusNoContent {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := alice.do("GET", "/me", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("GET /me after logout: %d", code)
	}
}

func TestCallbackRefusesForgedState(t *testing.T) {
	e := newEnv(t)
	c := e.browser()
	code, b := c.do("GET", "/auth/github/callback?code=x&state=forged", nil, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("callback without the state cookie: %d %s", code, b)
	}
}

// Acceptance: a user who cannot read a repo on GitHub cannot create a
// project from it.
func TestCreateProjectNeedsRepoAccess(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	e.gh.SetPrivate(repo, true)
	inst := e.gh.AddInstallation("acme", repo)
	hidden := e.gh.AddRepo("acme", "secret") // not in the installation
	e.gh.SetPermission(repo, "alice", fakegh.PermRead)

	alice := e.signedIn("alice") // Owner
	bob := e.signedIn("bob")     // Developer: has project:create, cannot read the repo
	team := defaultTeam(t, alice)

	code, b := bob.do("POST", "/teams/"+team.Id+"/projects", apiv1.ProjectCreate{Name: "web",
		Repo: apiv1.Repo{Owner: "acme", Name: "web", InstallationId: inst.ID}}, nil)
	if code != http.StatusForbidden || errCode(b) != "repo_not_readable" {
		t.Fatalf("bob creating from an unreadable repo: %d %s", code, b)
	}
	code, b = alice.do("POST", "/teams/"+team.Id+"/projects", apiv1.ProjectCreate{Name: "secret",
		Repo: apiv1.Repo{Owner: "acme", Name: hidden.Name, InstallationId: inst.ID}}, nil)
	if code != http.StatusForbidden || errCode(b) != "repo_not_readable" {
		t.Fatalf("a repo the App cannot see: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM projects`); n != 0 {
		t.Fatalf("%d projects after refusals", n)
	}

	p := e.createProject(alice, team.Id, repo, inst)
	if p.Slug != "web" || p.ProductionBranch != "main" || p.ProductionUrl != "https://web."+mainDomain || p.AutoDeployPaused {
		t.Fatalf("project: %+v", p)
	}
	var envs apiv1.EnvironmentList
	alice.do("GET", "/projects/"+p.Id+"/environments", nil, &envs)
	if len(envs.Items) != 1 || envs.Items[0].Kind != "production" || envs.Items[0].Hostname != "web."+mainDomain {
		t.Fatalf("environments: %+v", envs.Items)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE (kind = 'project' AND object_id = $1) OR (kind = 'environment' AND object_id = $2)`,
		p.Id, envs.Items[0].Id); n != 2 {
		t.Fatalf("outbox rows for the new project: %d", n)
	}
	// The same slug again conflicts; a reserved one is refused.
	code, b = alice.do("POST", "/teams/"+team.Id+"/projects", apiv1.ProjectCreate{Name: "web",
		Repo: apiv1.Repo{Owner: "acme", Name: "web", InstallationId: inst.ID}}, nil)
	if code != http.StatusConflict {
		t.Fatalf("duplicate slug: %d %s", code, b)
	}
	code, b = alice.do("POST", "/teams/"+team.Id+"/projects", apiv1.ProjectCreate{Name: "x", Slug: new("web-pr-12"),
		Repo: apiv1.Repo{Owner: "acme", Name: "web", InstallationId: inst.ID}}, nil)
	if code != http.StatusBadRequest || errCode(b) != "hostname_reserved" {
		t.Fatalf("preview-like slug: %d %s", code, b)
	}
}

// Acceptance: a signed push webhook creates exactly one build row; a bad
// signature is 401.
func TestPushWebhookCreatesOneBuild(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	p := e.createProject(alice, defaultTeam(t, alice).Id, repo, inst)

	sha := fakegh.RandomSHA()
	d, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: repo, After: sha, Message: "Ship it", Pusher: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if d.StatusCode != http.StatusAccepted {
		t.Fatalf("push delivery answered %d", d.StatusCode)
	}
	builds := func() []db.Build {
		bs, _, err := e.store.Builds.ListByProject(e.ctx, p.Id, db.Page{})
		if err != nil {
			t.Fatal(err)
		}
		return bs
	}
	bs := builds()
	if len(bs) != 1 {
		t.Fatalf("%d builds after one push", len(bs))
	}
	b := bs[0]
	if b.Status != "queued" || b.CommitSHA != sha || b.Branch != "main" || b.Trigger != "push" ||
		b.TriggeredBy == nil || *b.TriggeredBy != "alice" || b.CommitMessage == nil || *b.CommitMessage != "Ship it" {
		t.Fatalf("build: %+v", b)
	}
	if n := e.count(`SELECT count(*) FROM events`); n != 0 {
		t.Fatalf("queuing a build wrote %d events (build.started is the builder's)", n)
	}

	post := func(body []byte, sig, delivery string) int {
		req, _ := http.NewRequestWithContext(e.ctx, "POST", e.srv.URL+"/api/v1/github/webhook", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-GitHub-Delivery", delivery)
		if sig != "" {
			req.Header.Set("X-Hub-Signature-256", sig)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// GitHub redelivering the same delivery queues nothing more.
	if code := post(d.Body, d.Signature, d.ID); code != http.StatusAccepted {
		t.Fatalf("redelivery: %d", code)
	}
	// A bad or missing signature is 401 and queues nothing.
	if code := post(d.Body, fakegh.Sign("wrong-secret", d.Body), "other-1"); code != http.StatusUnauthorized {
		t.Fatalf("bad signature: %d", code)
	}
	tampered := bytes.Replace(d.Body, []byte(sha), []byte(fakegh.RandomSHA()), 1)
	if code := post(tampered, d.Signature, "other-2"); code != http.StatusUnauthorized {
		t.Fatalf("tampered body: %d", code)
	}
	if code := post(d.Body, "", "other-3"); code != http.StatusUnauthorized {
		t.Fatalf("missing signature: %d", code)
	}
	// Other branches and tags build nothing in Phase 1.
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: repo, Ref: "refs/heads/feature"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: repo, Ref: "refs/tags/v1"}); err != nil {
		t.Fatal(err)
	}
	if n := len(builds()); n != 1 {
		t.Fatalf("%d builds, want still 1", n)
	}
	// Paused auto-deploy: a push builds nothing.
	if code, b := alice.do("PUT", "/projects/"+p.Id+"/auto-deploy", map[string]bool{"paused": true}, nil); code != http.StatusOK {
		t.Fatalf("pause: %d %s", code, b)
	}
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: repo}); err != nil {
		t.Fatal(err)
	}
	if n := len(builds()); n != 1 {
		t.Fatalf("%d builds with auto-deploy paused", n)
	}
	// The API shows the build.
	var list apiv1.BuildList
	alice.do("GET", "/projects/"+p.Id+"/builds?status=queued", nil, &list)
	if len(list.Items) != 1 || list.Items[0].Id != b.ID {
		t.Fatalf("build list: %+v", list.Items)
	}
	var got apiv1.Build
	alice.do("GET", "/builds/"+b.ID, nil, &got)
	if got.CommitSha != sha {
		t.Fatalf("build: %+v", got)
	}
	// Cancel, then cancelling again conflicts.
	if code, body := alice.do("POST", "/builds/"+b.ID+"/cancel", nil, &got); code != http.StatusOK || got.Status != "cancelled" {
		t.Fatalf("cancel: %d %s", code, body)
	}
	if code, body := alice.do("POST", "/builds/"+b.ID+"/cancel", nil, nil); code != http.StatusConflict ||
		errCode(body) != "build_not_cancellable" {
		t.Fatalf("second cancel: %d %s", code, body)
	}
}

// seedReleases makes two deploy releases of the production environment,
// the second current, as ployd-build would.
func (e *env) seedReleases(projectID string) (db.Environment, db.Release, db.Release) {
	e.t.Helper()
	envRow, err := e.store.Environments.GetProduction(e.ctx, projectID)
	if err != nil {
		e.t.Fatal(err)
	}
	var rels []db.Release
	for i := range 2 {
		b, err := e.store.Builds.Create(e.ctx, db.Build{ProjectID: projectID, CommitSHA: fakegh.RandomSHA(),
			Branch: "main", Trigger: "push"})
		if err != nil {
			e.t.Fatal(err)
		}
		hash := "envhash-" + itoa(i)
		rel, err := e.store.Releases.Create(e.ctx, db.Release{EnvironmentID: envRow.ID, BuildID: &b.ID, Source: "deploy",
			Workload: "spa", EnvSnapshotHash: &hash})
		if err != nil {
			e.t.Fatal(err)
		}
		if err := e.store.Environments.SetCurrentRelease(e.ctx, envRow.ID, rel.ID); err != nil {
			e.t.Fatal(err)
		}
		rels = append(rels, rel)
	}
	envRow, _ = e.store.Environments.Get(e.ctx, envRow.ID)
	return envRow, rels[0], rels[1]
}

// Acceptance: rollback creates a source=rollback release and sets
// auto_deploy_paused, writing the outbox rows and release.rolled_back.
func TestRollback(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	bob := e.signedIn("bob") // Developer: rollback:preview only
	p := e.createProject(alice, defaultTeam(t, alice).Id, repo, inst)
	envRow, first, second := e.seedReleases(p.Id)
	outboxBefore := e.count(`SELECT count(*) FROM outbox`)

	code, b := bob.do("POST", "/environments/"+envRow.ID+"/rollback", map[string]string{"releaseId": first.ID}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("developer rolling back production: %d %s", code, b)
	}

	var rel apiv1.Release
	code, b = alice.do("POST", "/environments/"+envRow.ID+"/rollback", map[string]string{"releaseId": first.ID}, &rel)
	if code != http.StatusCreated {
		t.Fatalf("rollback: %d %s", code, b)
	}
	if rel.Source != "rollback" || rel.RolledBackFrom == nil || *rel.RolledBackFrom != first.ID || !*rel.Current ||
		rel.BuildId == nil || *rel.BuildId != *first.BuildID || rel.EnvSnapshotHash == nil || *rel.EnvSnapshotHash != "envhash-1" {
		t.Fatalf("rollback release: %+v", rel)
	}
	stored, err := e.store.Releases.Get(e.ctx, rel.Id)
	if err != nil || stored.Source != "rollback" {
		t.Fatalf("stored release: %+v %v", stored, err)
	}
	envNow, _ := e.store.Environments.Get(e.ctx, envRow.ID)
	if envNow.CurrentReleaseID == nil || *envNow.CurrentReleaseID != rel.Id {
		t.Fatalf("environment points at %v", envNow.CurrentReleaseID)
	}
	proj, _ := e.store.Projects.Get(e.ctx, p.Id)
	if !proj.AutoDeployPaused {
		t.Fatal("auto_deploy_paused not set by a production rollback")
	}
	for _, o := range [][2]string{{"release", rel.Id}, {"environment", envRow.ID}, {"project", p.Id}} {
		if n := e.count(`SELECT count(*) FROM outbox WHERE kind = $1 AND object_id = $2 AND id > $3`, o[0], o[1], outboxBefore); n != 1 {
			t.Fatalf("outbox %s %s: %d rows", o[0], o[1], n)
		}
	}
	evs, err := e.store.Events.ListAfter(e.ctx, p.TeamId, 0, 10)
	if err != nil || len(evs) != 1 || evs[0].Type != "release.rolled_back" {
		t.Fatalf("events: %+v %v", evs, err)
	}
	ev := evs[0]
	if ev.Data["releaseId"] != rel.Id || ev.Data["rolledBackFrom"] != first.ID || ev.Data["previousReleaseId"] != second.ID ||
		ev.Data["autoDeployPaused"] != true || ev.Data["envChanged"] != true {
		t.Fatalf("event data: %+v", ev.Data)
	}
	validateEvent(t, map[string]any{"id": ev.ID, "type": ev.Type, "occurredAt": ev.OccurredAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
		"teamId": ev.TeamID, "projectId": *ev.ProjectID, "environmentId": *ev.EnvironmentID, "actor": ev.Actor, "data": ev.Data})
	var listed struct {
		Items []apiv1.Event `json:"items"`
	}
	alice.do("GET", "/events?project="+p.Id+"&type=release.", nil, &listed)
	if len(listed.Items) != 1 || listed.Items[0].Id != ev.ID {
		t.Fatalf("GET /events: %+v", listed.Items)
	}

	// Rolling back again from a rollback reuses the original artifact.
	var again apiv1.Release
	if code, b := alice.do("POST", "/environments/"+envRow.ID+"/rollback", map[string]string{"releaseId": second.ID}, &again); code != http.StatusCreated {
		t.Fatalf("second rollback: %d %s", code, b)
	}
	var third apiv1.Release
	if code, b := alice.do("POST", "/environments/"+envRow.ID+"/rollback", map[string]string{"releaseId": rel.Id}, &third); code != http.StatusCreated ||
		*third.RolledBackFrom != first.ID {
		t.Fatalf("rollback to a rollback: %d %s", code, b)
	}
	// Errors: the current release, another environment's release.
	if code, b := alice.do("POST", "/environments/"+envRow.ID+"/rollback", map[string]string{"releaseId": third.Id}, nil); code != http.StatusConflict {
		t.Fatalf("rollback to current: %d %s", code, b)
	}
	if code, b := alice.do("POST", "/environments/"+envRow.ID+"/rollback", map[string]string{"releaseId": "rel_01jf3v8k2m4n6p8r0s2t4v6x8z"}, nil); code != http.StatusConflict ||
		errCode(b) != "release_not_in_environment" {
		t.Fatalf("unknown release: %d %s", code, b)
	}

	// While paused a push builds nothing; resuming lets the next one build.
	seeded := e.count(`SELECT count(*) FROM builds WHERE trigger = 'push'`)
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: repo}); err != nil {
		t.Fatal(err)
	}
	n := e.count(`SELECT count(*) FROM builds WHERE trigger = 'push'`) - seeded
	if n != 0 {
		t.Fatalf("%d push builds while paused", n)
	}
	var pr apiv1.Project
	if code, b := alice.do("PUT", "/projects/"+p.Id+"/auto-deploy", map[string]bool{"paused": false}, &pr); code != http.StatusOK || pr.AutoDeployPaused {
		t.Fatalf("resume: %d %s", code, b)
	}
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: repo}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM builds WHERE trigger = 'push'`) - seeded; n != 1 {
		t.Fatalf("%d push builds after resume", n)
	}
	// Releases list and pin.
	var rl apiv1.ReleaseList
	alice.do("GET", "/environments/"+envRow.ID+"/releases", nil, &rl)
	if len(rl.Items) != 5 || rl.Items[0].Id != third.Id || rl.Items[0].CommitSha == nil {
		t.Fatalf("releases: %d %+v", len(rl.Items), rl.Items[0])
	}
	var pinned apiv1.Release
	if code, b := alice.do("PATCH", "/releases/"+first.ID, map[string]bool{"pinned": true}, &pinned); code != http.StatusOK || !pinned.Pinned {
		t.Fatalf("pin: %d %s", code, b)
	}
}

func TestEnvVars(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	bob := e.signedIn("bob") // Developer: secrets:preview only
	p := e.createProject(alice, defaultTeam(t, alice).Id, repo, inst)

	mk := func(c *client, key, kind, scope string) (int, []byte) {
		return c.do("POST", "/projects/"+p.Id+"/env-vars", apiv1.EnvVarCreate{Key: key, Value: new("s3cret"),
			Kind: apiv1.EnvKind(kind), Scope: scope}, nil)
	}
	if code, b := mk(bob, "API_KEY", "runtime", "production"); code != http.StatusForbidden {
		t.Fatalf("developer writing a production var: %d %s", code, b)
	}
	for _, scope := range []string{"staging", "branch:", "branch:a b"} {
		if code, b := mk(alice, "API_KEY", "runtime", scope); code != http.StatusBadRequest {
			t.Fatalf("scope %q: %d %s", scope, code, b)
		}
	}
	if code, b := mk(alice, "PUBLIC_X", "runtime_public", "production"); code != http.StatusBadRequest {
		t.Fatalf("runtime_public without runtimePublicEnv: %d %s", code, b)
	}
	var v apiv1.EnvVar
	code, b := alice.do("POST", "/projects/"+p.Id+"/env-vars", apiv1.EnvVarCreate{Key: "API_KEY", Value: new("s3cret"),
		Kind: "runtime", Scope: "production"}, &v)
	if code != http.StatusCreated || v.Value != nil || *v.ReachesBrowser {
		t.Fatalf("create: %d %s", code, b)
	}
	if code, b := mk(alice, "API_KEY", "runtime", "production"); code != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", code, b)
	}
	stored, err := e.store.EnvVars.GetWithValue(e.ctx, v.Id)
	if err != nil || stored.Value != "s3cret" {
		t.Fatalf("stored: %+v %v", stored, err)
	}
	if code, b := alice.do("PATCH", "/env-vars/"+v.Id, apiv1.EnvVarUpdate{Value: new("n3w")}, nil); code != http.StatusOK {
		t.Fatalf("update: %d %s", code, b)
	}
	if code, b := bob.do("PATCH", "/env-vars/"+v.Id, apiv1.EnvVarUpdate{Value: new("x")}, nil); code != http.StatusForbidden {
		t.Fatalf("developer updating a production var: %d %s", code, b)
	}
	var res struct {
		Created, Updated, Skipped []string
	}
	code, b = alice.do("POST", "/projects/"+p.Id+"/env-vars/import", map[string]any{
		"dotenv": "# comment\nexport API_KEY=over\nDB_URL=\"postgres://x\\ny\"\nNAME='lit # x' # trailing\n",
		"scope":  "production", "kind": "build"}, &res)
	if code != http.StatusOK || strings.Join(res.Created, ",") != "DB_URL,NAME" || strings.Join(res.Skipped, ",") != "API_KEY" {
		t.Fatalf("import: %d %s", code, b)
	}
	all, _ := e.store.EnvVars.ListWithValues(e.ctx, p.Id)
	vals := map[string]string{}
	for _, x := range all {
		vals[x.Key] = x.Value
	}
	if vals["DB_URL"] != "postgres://x\ny" || vals["NAME"] != "lit # x" || vals["API_KEY"] != "n3w" {
		t.Fatalf("imported values: %q", vals)
	}
	var list struct {
		Items   []apiv1.EnvVar `json:"items"`
		Missing []string       `json:"missing"`
	}
	bob.do("GET", "/projects/"+p.Id+"/env-vars", nil, &list)
	if len(list.Items) != 3 {
		t.Fatalf("list: %+v", list)
	}
	if code, b := alice.do("DELETE", "/env-vars/"+v.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action LIKE 'env_var.%'`); n != 4 {
		t.Fatalf("env var writes audited: %d", n)
	}
}

func TestExternalEnvVars(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	p := e.createProject(alice, defaultTeam(t, alice).Id, repo, inst)
	post := func(c apiv1.EnvVarCreate) (int, []byte, apiv1.EnvVar) {
		var v apiv1.EnvVar
		code, b := alice.do("POST", "/projects/"+p.Id+"/env-vars", c, &v)
		return code, b, v
	}
	ref := func(store, key string) *apiv1.ExternalSecretRef {
		return &apiv1.ExternalSecretRef{Store: store, Key: key}
	}
	for name, c := range map[string]apiv1.EnvVarCreate{
		"unallowed store": {Key: "A", External: ref("other", "kv/a"), Kind: "runtime", Scope: "production"},
		"no key":          {Key: "A", External: ref("vault", ""), Kind: "runtime", Scope: "production"},
		"build kind":      {Key: "A", External: ref("vault", "kv/a"), Kind: "build", Scope: "production"},
		"both":            {Key: "A", Value: new("x"), External: ref("vault", "kv/a"), Kind: "runtime", Scope: "production"},
		"neither":         {Key: "A", Kind: "runtime", Scope: "production"},
	} {
		if code, b, _ := post(c); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, code, b)
		}
	}
	code, b, v := post(apiv1.EnvVarCreate{Key: "DB_PASSWORD", External: &apiv1.ExternalSecretRef{Store: "vault", Key: "kv/db", Property: new("password")},
		Kind: "runtime", Scope: "production"})
	if code != http.StatusCreated || v.External == nil || v.External.Store != "vault" || *v.External.Property != "password" {
		t.Fatalf("create: %d %s", code, b)
	}
	if code, b := alice.do("PATCH", "/env-vars/"+v.Id, apiv1.EnvVarUpdate{Kind: new(apiv1.EnvKind("runtime"))}, nil); code != http.StatusBadRequest {
		t.Fatalf("kind-only patch of an external var: %d %s", code, b)
	}
	if code, b := alice.do("PATCH", "/env-vars/"+v.Id, apiv1.EnvVarUpdate{External: ref("other", "x")}, nil); code != http.StatusBadRequest {
		t.Fatalf("patch to an unallowed store: %d %s", code, b)
	}
	var back, again apiv1.EnvVar // a decode keeps fields the reply omits
	if code, b := alice.do("PATCH", "/env-vars/"+v.Id, apiv1.EnvVarUpdate{Value: new("plain")}, &back); code != http.StatusOK || back.External != nil {
		t.Fatalf("back to a value: %d %s", code, b)
	}
	if code, b := alice.do("PATCH", "/env-vars/"+v.Id, apiv1.EnvVarUpdate{External: ref("vault", "kv/db2")}, &again); code != http.StatusOK || again.External == nil || again.External.Key != "kv/db2" {
		t.Fatalf("to external: %d %s", code, b)
	}
	var in apiv1.InstallSettings
	alice.do("GET", "/install", nil, &in)
	if in.ExternalSecretStores == nil || len(*in.ExternalSecretStores) != 1 {
		t.Fatalf("install stores: %+v", in.ExternalSecretStores)
	}
}

func TestGuard(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	p := e.createProject(alice, team.Id, repo, inst)

	anon := e.browser()
	if code, _ := anon.do("GET", "/projects/"+p.Id, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", code)
	}
	if code, _ := e.bearer("pld_nope").do("GET", "/me", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("unknown token: %d", code)
	}
	// A member of another team does not see the project.
	other, err := e.store.Teams.Create(e.ctx, db.Team{Slug: "other", Name: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	role, err := e.store.Roles.Create(e.ctx, db.Role{TeamID: other.ID, Name: "Owner", Template: "owner",
		Permissions: []string{"view", "project:create"}})
	if err != nil {
		t.Fatal(err)
	}
	e.gh.AddUser(fakegh.User{Login: "carol", Orgs: []string{"acme"}})
	carol := e.browser()
	carol.signIn("carol", "/") // joins default as Developer
	cu, _ := e.store.Users.GetByGithubLogin(e.ctx, "carol")
	if err := e.store.Memberships.Remove(e.ctx, cu.ID, team.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Memberships.Add(e.ctx, cu.ID, other.ID, role.ID, nil); err != nil {
		t.Fatal(err)
	}
	if code, _ := carol.do("GET", "/projects/"+p.Id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("outsider reading a project: %d", code)
	}
	if code, _ := carol.do("GET", "/teams/"+team.Id+"/projects", nil, nil); code != http.StatusNotFound {
		t.Fatalf("outsider listing a team: %d", code)
	}
	var teams apiv1.TeamList
	carol.do("GET", "/teams", nil, &teams)
	if len(teams.Items) != 1 || teams.Items[0].Id != other.ID {
		t.Fatalf("carol's teams: %+v", teams.Items)
	}
	// A platform admin reaches every team; their write there is audited.
	e.gh.AddUser(fakegh.User{Login: "root"})
	root := e.browser()
	root.signIn("root", "/")
	ru, _ := e.store.Users.GetByGithubLogin(e.ctx, "root")
	if err := e.store.Memberships.Remove(e.ctx, ru.ID, team.Id); err != nil {
		t.Fatal(err)
	}
	if code, b := root.do("PATCH", "/projects/"+p.Id, apiv1.ProjectUpdate{Name: new("Web")}, nil); code != http.StatusOK {
		t.Fatalf("platform admin update: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE actor_type = 'platform_admin'`); n < 1 {
		t.Fatal("platform admin access not audited")
	}
	// Install settings: everyone reads, only platform admins write.
	var st apiv1.InstallSettings
	alice.do("GET", "/install", nil, &st)
	if st.MainDomain == nil || *st.MainDomain != mainDomain || st.GithubApp == nil || st.GithubApp.InstallUrl == nil {
		t.Fatalf("install: %+v", st)
	}
	if code, _ := alice.do("PATCH", "/install", apiv1.InstallSettingsUpdate{MaxPreviews: new(3)}, nil); code != http.StatusForbidden {
		t.Fatalf("non-admin PATCH /install: %d", code)
	}
	if code, b := root.do("PATCH", "/install", apiv1.InstallSettingsUpdate{MaxPreviews: new(3),
		SignIn: &apiv1.SignInRules{GithubOrganizations: &[]string{"acme", "beta"}}}, &st); code != http.StatusOK ||
		st.MaxPreviews != 3 || len(*st.SignIn.GithubOrganizations) != 2 {
		t.Fatalf("admin PATCH /install: %d %s", code, b)
	}
	// Reading endpoints.
	var perms apiv1.PermissionList
	alice.do("GET", "/permissions", nil, &perms)
	var roles apiv1.RoleList
	alice.do("GET", "/teams/"+team.Id+"/roles", nil, &roles)
	if len(perms.Items) == 0 || len(roles.Items) != 3 || *roles.Items[0].MemberCount < 1 {
		t.Fatalf("permissions %d, roles %+v", len(perms.Items), roles.Items)
	}
	alice.do("GET", "/teams/"+team.Id+"/roles/"+roles.Items[0].Id, nil, nil)
	alice.do("GET", "/teams/"+team.Id+"/members", nil, nil)
	alice.do("GET", "/teams/"+team.Id, nil, nil)
	var ins struct {
		Items      []apiv1.GithubInstallation `json:"items"`
		InstallURL string                     `json:"installUrl"`
	}
	alice.do("GET", "/github/installations", nil, &ins)
	if len(ins.Items) != 1 || ins.Items[0].Id != inst.ID || !strings.HasSuffix(ins.InstallURL, "/installations/new") {
		t.Fatalf("installations: %+v", ins)
	}
	var repos struct {
		Items []apiv1.GithubRepository `json:"items"`
	}
	alice.do("GET", "/github/installations/"+itoa(int(inst.ID))+"/repositories?q=WE", nil, &repos)
	if len(repos.Items) != 1 || repos.Items[0].Name != "web" {
		t.Fatalf("repos: %+v", repos)
	}
	// A manual build of the production branch.
	var bld apiv1.Build
	if code, b := alice.do("POST", "/projects/"+p.Id+"/builds", map[string]string{"branch": "main",
		"commitSha": fakegh.RandomSHA()}, &bld); code != http.StatusCreated || bld.Trigger != "manual" {
		t.Fatalf("manual build: %d %s", code, b)
	}
	if code, b := alice.do("POST", "/projects/"+p.Id+"/builds", map[string]string{"branch": "feature",
		"commitSha": fakegh.RandomSHA()}, nil); code != http.StatusBadRequest {
		t.Fatalf("preview build in Phase 1: %d %s", code, b)
	}
	// Delete the project.
	if code, b := alice.do("DELETE", "/projects/"+p.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, b)
	}
}

// PLOYD_DEV_BOOTSTRAP_TOKEN: the token works as the default team's Owner
// and can create a project, and as the platform admin it was made for, so
// it can create a team (the kind e2e harness relies on both). A team API
// token left with the same secret by an earlier Bootstrap is replaced.
func TestBootstrapToken(t *testing.T) {
	e := newEnv(t)
	for range 2 { // idempotent
		if err := e.api.Bootstrap(e.ctx, "pld_dev_bootstrap", "ployd-dev-admin"); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.count(`SELECT count(*) FROM user_tokens`); n != 1 {
		t.Fatalf("%d personal tokens", n)
	}
	if n := e.count(`SELECT count(*) FROM api_tokens`); n != 0 {
		t.Fatalf("%d team tokens", n)
	}
	c := e.bearer("pld_dev_bootstrap")
	var me apiv1.Me
	if code, b := c.do("GET", "/me", nil, &me); code != http.StatusOK || !me.PlatformAdmin {
		t.Fatalf("GET /me: %d %s", code, b)
	}
	team := defaultTeam(t, c)
	if code, b := c.do("POST", "/teams", apiv1.TeamCreate{Slug: "second", Name: "Second"}, nil); code != http.StatusCreated {
		t.Fatalf("create team: %d %s", code, b)
	}
	repo := e.gh.AddRepo("acme", "spa")
	inst := e.gh.AddInstallation("acme", repo)
	p := e.createProject(c, team.Id, repo, inst)
	if p.ProductionUrl != "https://spa."+mainDomain {
		t.Fatalf("project: %+v", p)
	}
	u, err := e.store.Users.GetByGithubLogin(e.ctx, "ployd-dev-admin")
	if err != nil || !u.IsInstallAdmin {
		t.Fatalf("bootstrap user: %+v %v", u, err)
	}
}

// An install bootstrapped before the token became personal kept a team
// token with the secret: the next Bootstrap replaces it, so the secret
// carries the admin's platform-admin standing.
func TestBootstrapReplacesTeamToken(t *testing.T) {
	e := newEnv(t)
	if err := e.api.Bootstrap(e.ctx, "pld_dev_bootstrap", "ployd-dev-admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Pool.Exec(e.ctx, `DELETE FROM user_tokens`); err != nil {
		t.Fatal(err)
	}
	team, err := e.store.Teams.GetBySlug(e.ctx, apiserver.DefaultTeamSlug)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := e.store.Roles.GetByTemplate(e.ctx, team.ID, "owner")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("pld_dev_bootstrap"))
	if _, err := e.store.Tokens.Create(e.ctx, db.APIToken{TeamID: team.ID, Name: "dev-bootstrap", Prefix: "pld_dev_",
		Hash: sum[:], RoleID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	if err := e.api.Bootstrap(e.ctx, "pld_dev_bootstrap", "ployd-dev-admin"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM api_tokens`); n != 0 {
		t.Fatalf("%d team tokens", n)
	}
	var me apiv1.Me
	if code, b := e.bearer("pld_dev_bootstrap").do("GET", "/me", nil, &me); code != http.StatusOK || !me.PlatformAdmin {
		t.Fatalf("GET /me: %d %s", code, b)
	}
}

// Every operation not served yet (a later phase, or listed in notYet)
// answers 501 with the standard error body.
func TestEveryLaterPhaseOperationIs501(t *testing.T) {
	e := newEnv(t)
	spec, err := apiv1.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	anon := e.browser()
	n := 0
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			ph, _ := op.Extensions["x-ployd-phase"].(float64)
			id := strings.ToLower(op.OperationID[:1]) + op.OperationID[1:]
			if _, pending := apiserver.NotYet[id]; !pending && int(ph) <= apiserver.ReleasePhase {
				continue
			}
			p := path
			for _, prm := range []string{"{team}", "{user}", "{role}", "{envVar}", "{build}", "{environment}",
				"{release}", "{project}", "{domain}", "{token}"} {
				p = strings.ReplaceAll(p, prm, "x")
			}
			code, b := anon.do(method, p, map[string]any{}, nil)
			if code != http.StatusNotImplemented || errCode(b) != "not_implemented" {
				t.Errorf("%s %s: %d %s", method, path, code, b)
			}
			n++
		}
	}
	if n != len(apiserver.NotYet) {
		t.Fatalf("%d operations answered 501, notYet lists %d", n, len(apiserver.NotYet))
	}
}

func TestGithubListsAndInstallAreNarrowedToCaller(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	e.gh.SetPrivate(repo, true)
	inst := e.gh.AddInstallation("acme", repo)
	e.gh.SetPermission(repo, "alice", fakegh.PermRead)
	alice, bob := e.signedIn("alice"), e.signedIn("bob") // bob cannot read the repo

	var ins struct {
		Items []apiv1.GithubInstallation `json:"items"`
	}
	bob.do("GET", "/github/installations", nil, &ins)
	if len(ins.Items) != 0 {
		t.Fatalf("bob sees installations: %+v", ins.Items)
	}
	var repos struct {
		Items []apiv1.GithubRepository `json:"items"`
	}
	bob.do("GET", "/github/installations/"+itoa(int(inst.ID))+"/repositories", nil, &repos)
	if len(repos.Items) != 0 {
		t.Fatalf("bob sees repositories: %+v", repos.Items)
	}
	alice.do("GET", "/github/installations/"+itoa(int(inst.ID))+"/repositories", nil, &repos)
	if len(repos.Items) != 1 {
		t.Fatalf("alice sees %+v", repos.Items)
	}
	var st apiv1.InstallSettings
	bob.do("GET", "/install", nil, &st)
	if st.PlatformAdmins == nil || len(*st.PlatformAdmins) != 0 || st.SignIn.GithubOrganizations != nil {
		t.Fatalf("non-admin sees admin fields: %+v", st)
	}
}
