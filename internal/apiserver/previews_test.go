// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
	"github.com/thebluefowl/ployd/internal/previews"
)

const previewDomain = "preview.test"

type previewEnv struct {
	*env
	repo  *fakegh.Repo
	inst  *fakegh.Installation
	alice *client // Owner
	bob   *client // Developer
	p     apiv1.Project
}

func newPreviewEnv(t *testing.T) *previewEnv {
	t.Helper()
	e := newEnv(t)
	info, _ := e.install.Get(e.ctx)
	info.PreviewDomain = previewDomain
	if err := e.install.Update(e.ctx, info); err != nil {
		t.Fatal(err)
	}
	e.allowOrgs("acme")
	pe := &previewEnv{env: e}
	pe.repo = e.gh.AddRepo("acme", "web")
	pe.inst = e.gh.AddInstallation("acme", pe.repo)
	pe.alice = e.signedIn("alice")
	pe.bob = e.signedIn("bob")
	pe.p = e.createProject(pe.alice, defaultTeam(t, pe.alice).Id, pe.repo, pe.inst)
	return pe
}

func (e *previewEnv) previewOf(pr int) db.Environment {
	e.t.Helper()
	var id string
	if err := e.store.Pool.QueryRow(e.ctx, `SELECT id FROM environments WHERE project_id = $1 AND ref_pr = $2`,
		e.p.Id, pr).Scan(&id); err != nil {
		e.t.Fatalf("preview of PR %d: %v", pr, err)
	}
	env, _ := e.store.Environments.Get(e.ctx, id)
	return env
}

func (e *previewEnv) notifier() *previews.Notifier {
	e.t.Helper()
	gh, err := apiserver.NewGitHub(apiserver.GitHubConfig{APIURL: e.gh.URL, WebURL: e.gh.URL, AppID: e.gh.AppID(),
		PrivateKeyPEM: e.gh.PrivateKeyPEM()})
	if err != nil {
		e.t.Fatal(err)
	}
	n := &previews.Notifier{Store: e.store, GitHub: apiserver.PreviewGitHub(gh)}
	if _, err := n.Step(e.ctx); err != nil { // sets the cursor
		e.t.Fatal(err)
	}
	return n
}

func (e *previewEnv) step(n *previews.Notifier) {
	e.t.Helper()
	if _, err := n.Step(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// insertEvent writes what ployd-build or the operator would.
func (e *previewEnv) insertEvent(typ string, envID *string, data map[string]any) {
	e.t.Helper()
	tm := defaultTeam(e.t, e.alice)
	if _, err := e.store.Events.Insert(e.ctx, db.Event{Type: typ, TeamID: tm.Id, ProjectID: &e.p.Id, EnvironmentID: envID,
		Actor: db.EventActor{Type: "system"}, Data: data}); err != nil {
		e.t.Fatal(err)
	}
}

// Acceptance: a pull request opened creates its preview (on the preview
// domain) and a build; a push updates it; closing it deletes the
// Environment and posts the final GitHub status. The PR gets a Deployment
// and one comment, updated in place.
func TestPullRequestPreviewLifecycle(t *testing.T) {
	e := newPreviewEnv(t)
	n := e.notifier()
	sha := fakegh.RandomSHA()
	d, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Number: 7, Base: e.repo, HeadRef: "feat/login", HeadSHA: sha})
	if err != nil || d.StatusCode != http.StatusAccepted {
		t.Fatalf("PR opened: %v %d %s", err, d.StatusCode, d.ResponseBody)
	}
	env := e.previewOf(7)
	if env.Hostname != "web-pr-7.preview.test" || env.Kind != "preview" || env.FromFork {
		t.Fatalf("preview: %+v", env)
	}
	builds := e.count(`SELECT count(*) FROM builds WHERE project_id = $1 AND pr_number = 7 AND status = 'queued'
		AND trigger = 'pull_request' AND branch = 'feat/login'`, e.p.Id)
	if builds != 1 || e.count(`SELECT count(*) FROM events WHERE type = 'preview.created' AND environment_id = $1`, env.ID) != 1 {
		t.Fatal("no build or no preview.created")
	}
	// Redelivered: nothing new.
	if _, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Action: "synchronize", Number: 7, Base: e.repo,
		HeadRef: "feat/login", HeadSHA: fakegh.RandomSHA()}); err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT count(*) FROM builds WHERE pr_number = 7`) != 2 ||
		e.count(`SELECT count(*) FROM environments WHERE kind = 'preview'`) != 1 {
		t.Fatal("a push to the PR should add a build to the same preview")
	}
	// The build starts, the preview serves: a Deployment and one comment.
	e.insertEvent("build.started", nil, map[string]any{"buildId": "bld_x", "commitSha": sha, "branch": "feat/login",
		"pullRequest": 7, "trigger": "pull_request"})
	e.step(n)
	e.insertEvent("deploy.succeeded", &env.ID, map[string]any{"commitSha": sha})
	e.step(n)
	deps := e.gh.Deployments(e.repo)
	if len(deps) != 1 || deps[0].Ref != sha || len(deps[0].Statuses) != 2 || deps[0].Statuses[1].State != "success" ||
		deps[0].Statuses[1].EnvironmentURL != "https://web-pr-7.preview.test/" {
		t.Fatalf("deployments: %+v", deps)
	}
	cs := e.gh.Comments(e.repo, 7)
	if len(cs) != 1 || cs[0].Edits != 1 || !strings.Contains(cs[0].Body, "Ready") {
		t.Fatalf("comments: %+v", cs)
	}
	// Closed: the Environment goes, with preview.deleted, and GitHub gets
	// the final status.
	if _, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Action: "closed", Number: 7, Base: e.repo,
		HeadRef: "feat/login", HeadSHA: sha}); err != nil {
		t.Fatal(err)
	}
	env = e.previewOf(7)
	if env.State != "deleted" ||
		e.count(`SELECT count(*) FROM events WHERE type = 'preview.deleted' AND data->>'reason' = 'pr_closed'`) != 1 ||
		e.count(`SELECT count(*) FROM outbox WHERE kind = 'environment' AND object_id = $1`, env.ID) < 2 {
		t.Fatalf("closed: %+v", env)
	}
	e.step(n)
	head := *env.HeadSHA
	st := e.gh.Statuses(e.repo, head)
	if len(st) != 1 || st[0].State != "success" || st[0].Context != previews.StatusContext {
		t.Fatalf("final status on %s: %+v", head, st)
	}
	deps = e.gh.Deployments(e.repo)
	if last := deps[0].Statuses[len(deps[0].Statuses)-1]; last.State != "inactive" {
		t.Fatalf("deployment after close: %+v", deps[0])
	}
	if cs := e.gh.Comments(e.repo, 7); len(cs) != 1 || !strings.Contains(cs[0].Body, "Deleted") {
		t.Fatalf("comment after close: %+v", cs)
	}
	// Queued builds of the PR were cancelled.
	if e.count(`SELECT count(*) FROM builds WHERE pr_number = 7 AND status = 'queued'`) != 0 {
		t.Fatal("queued builds survive the close")
	}
}

// Acceptance: a fork PR does not build until approved, and approving it
// still gives it no project secrets (the preview is marked from_fork).
func TestForkPullRequestWaitsForApproval(t *testing.T) {
	e := newPreviewEnv(t)
	fork := e.gh.AddFork(e.repo, "mallory")
	if _, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Number: 9, Base: e.repo, Head: fork, HeadRef: "x"}); err != nil {
		t.Fatal(err)
	}
	env := e.previewOf(9)
	if !env.FromFork {
		t.Fatal("fork preview not marked")
	}
	var b db.Build
	bs, _, _ := e.store.Builds.ListByProject(e.ctx, e.p.Id, db.Page{})
	for _, x := range bs {
		if x.PRNumber != nil && *x.PRNumber == 9 {
			b = x
		}
	}
	if b.Status != "awaiting_approval" || !b.FromFork {
		t.Fatalf("fork build: %+v", b)
	}
	if _, err := e.store.Builds.ClaimNext(e.ctx, "test", db.NewID(db.PrefixRelease), nil); err == nil {
		t.Fatal("an unapproved fork build was claimed")
	}
	// A Viewer-less check: bob (Developer) holds deploy:preview.
	var got apiv1.Build
	if code, body := e.bob.do("POST", "/builds/"+b.ID+"/approve", nil, &got); code != http.StatusOK || got.Status != "queued" {
		t.Fatalf("approve: %d %s", code, body)
	}
	if code, body := e.bob.do("POST", "/builds/"+b.ID+"/approve", nil, nil); code != http.StatusConflict {
		t.Fatalf("approve twice: %d %s", code, body)
	}
	job, err := e.store.Builds.ClaimNext(e.ctx, "test", db.NewID(db.PrefixRelease), nil)
	if err != nil || job.ID != b.ID || !job.FromFork || job.Approval != "approved" {
		t.Fatalf("approved fork build not runnable: %+v %v", job, err)
	}
	if e.count(`SELECT count(*) FROM audit_events WHERE action = 'build.approve'`) != 1 {
		t.Fatal("approval not audited")
	}
}

// Preview mode branch: one branch gets a preview, PRs do not; deleting the
// branch or switching the mode off deletes it.
func TestBranchPreviewMode(t *testing.T) {
	e := newPreviewEnv(t)
	mode := func(m apiv1.PreviewMode, branch *string) int {
		body := map[string]any{"preview": map[string]any{"mode": m, "branch": branch}}
		code, b := e.alice.do("PATCH", "/projects/"+e.p.Id, body, nil)
		if code >= 300 {
			t.Logf("%s", b)
		}
		return code
	}
	if code := mode("branch", nil); code != http.StatusBadRequest {
		t.Fatalf("branch mode without a branch: %d", code)
	}
	if code := mode("branch", new("staging")); code != http.StatusOK {
		t.Fatalf("branch mode: %d", code)
	}
	if _, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Number: 3, Base: e.repo}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: e.repo, Ref: "refs/heads/other"}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM environments WHERE kind = 'preview'`); n != 0 {
		t.Fatalf("%d previews, want none", n)
	}
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: e.repo, Ref: "refs/heads/staging"}); err != nil {
		t.Fatal(err)
	}
	var host, state string
	if err := e.store.Pool.QueryRow(e.ctx, `SELECT hostname, state FROM environments WHERE kind = 'preview'`).Scan(&host, &state); err != nil ||
		host != "web-staging.preview.test" {
		t.Fatalf("branch preview: %s %v", host, err)
	}
	if e.count(`SELECT count(*) FROM builds WHERE branch = 'staging' AND trigger = 'push' AND pr_number IS NULL`) != 1 {
		t.Fatal("no build of the preview branch")
	}
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: e.repo, Ref: "refs/heads/staging", Deleted: true}); err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT count(*) FROM events WHERE type = 'preview.deleted' AND data->>'reason' = 'branch_deleted'`) != 1 {
		t.Fatal("deleting the branch did not delete the preview")
	}
	// Pushed again, then previews turned off: deleted (manual).
	if _, err := e.gh.SendPush(e.ctx, fakegh.Push{Repo: e.repo, Ref: "refs/heads/staging"}); err != nil {
		t.Fatal(err)
	}
	if code := mode("none", nil); code != http.StatusOK {
		t.Fatal("mode none")
	}
	if e.count(`SELECT count(*) FROM environments WHERE kind = 'preview' AND state <> 'deleted'`) != 0 {
		t.Fatal("previews survive mode none")
	}
}

// Env var scopes: preview and branch:<name> are preview permissions; the
// build-time values decide whether promote rebuilds.
func TestEnvVarScopesAndPromote(t *testing.T) {
	e := newPreviewEnv(t)
	mk := func(c *client, key, kind, scope, value string) int {
		code, _ := c.do("POST", "/projects/"+e.p.Id+"/env-vars", apiv1.EnvVarCreate{Key: key, Value: new(value),
			Kind: apiv1.EnvKind(kind), Scope: scope}, nil)
		return code
	}
	if code := mk(e.bob, "API", "runtime", "preview", "p"); code != http.StatusCreated {
		t.Fatalf("developer, preview scope: %d", code)
	}
	if code := mk(e.bob, "API", "runtime", "branch:feat/x", "b"); code != http.StatusCreated {
		t.Fatalf("developer, branch scope: %d", code)
	}
	if code := mk(e.bob, "API", "runtime", "production", "x"); code != http.StatusForbidden {
		t.Fatalf("developer, production scope: %d", code)
	}
	var list struct{ Items []apiv1.EnvVar }
	e.alice.do("GET", "/projects/"+e.p.Id+"/env-vars?scope=branch:feat/x", nil, &list)
	if len(list.Items) != 1 {
		t.Fatalf("list by scope: %+v", list.Items)
	}

	// A preview release (SPA) to promote.
	if _, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Number: 4, Base: e.repo, HeadRef: "feat/x"}); err != nil {
		t.Fatal(err)
	}
	prev := e.previewOf(4)
	b, err := e.store.Builds.Create(e.ctx, db.Build{ProjectID: e.p.Id, CommitSHA: fakegh.RandomSHA(), Branch: "feat/x",
		PRNumber: new(4), Trigger: "pull_request", Status: "succeeded"})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := e.store.Releases.Create(e.ctx, db.Release{EnvironmentID: prev.ID, BuildID: &b.ID, Source: "deploy", Workload: "spa"})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.store.Environments.SetCurrentRelease(e.ctx, prev.ID, rel.ID)

	// Same build-time values (none of build kind): reused, 201.
	var out apiv1.Release
	if code, body := e.bob.do("POST", "/releases/"+rel.ID+"/promote", nil, nil); code != http.StatusForbidden {
		t.Fatalf("developer promoting: %d %s", code, body)
	}
	code, body := e.alice.do("POST", "/releases/"+rel.ID+"/promote", nil, &out)
	if code != http.StatusCreated || out.Source != "promote" || !*out.Current {
		t.Fatalf("promote: %d %s", code, body)
	}
	prod, _ := e.store.Environments.GetProduction(e.ctx, e.p.Id)
	promoted, _ := e.store.Releases.Get(e.ctx, out.Id)
	if *prod.CurrentReleaseID != out.Id || promoted.RolledBackFrom == nil || *promoted.RolledBackFrom != rel.ID {
		t.Fatalf("production after promote: %+v %+v", prod, promoted)
	}
	if e.count(`SELECT count(*) FROM events WHERE type = 'release.promoted' AND data->>'rebuilt' = 'false'
		AND data->>'fromReleaseId' = $1`, rel.ID) != 1 {
		t.Fatal("no release.promoted")
	}
	// A build-time value that differs (the branch scope wins for the
	// preview): rebuilt with production values, 202.
	if code := mk(e.alice, "API_URL", "build", "branch:feat/x", "https://staging"); code != http.StatusCreated {
		t.Fatal("build var")
	}
	if code := mk(e.alice, "API_URL", "build", "production", "https://prod"); code != http.StatusCreated {
		t.Fatal("build var")
	}
	var rb apiv1.Build
	code, body = e.alice.do("POST", "/releases/"+rel.ID+"/promote", nil, &rb)
	if code != http.StatusAccepted || rb.Trigger != "promote" || rb.Branch != "main" || rb.CommitSha != b.CommitSHA {
		t.Fatalf("promote with a differing build var: %d %s", code, body)
	}
	job, _ := e.store.Builds.GetJob(e.ctx, rb.Id)
	if job.PromotedFrom == nil || *job.PromotedFrom != rel.ID {
		t.Fatalf("promoted_from: %+v", job.PromotedFrom)
	}
	// The same value in both: reused again.
	if code := mk(e.alice, "API_URL", "build", "preview", "x"); code != http.StatusCreated {
		t.Fatal("preview build var")
	}
	var vs struct{ Items []apiv1.EnvVar }
	e.alice.do("GET", "/projects/"+e.p.Id+"/env-vars?scope=branch:feat/x", nil, &vs)
	for _, v := range vs.Items {
		if v.Key == "API_URL" {
			e.alice.do("PATCH", "/env-vars/"+v.Id, apiv1.EnvVarUpdate{Value: new("https://prod")}, nil)
		}
	}
	if code, body := e.alice.do("POST", "/releases/"+rel.ID+"/promote", nil, nil); code != http.StatusCreated {
		t.Fatalf("promote with equal values: %d %s", code, body)
	}
	// Production releases cannot be promoted.
	if code, _ := e.alice.do("POST", "/releases/"+out.Id+"/promote", nil, nil); code != http.StatusConflict {
		t.Fatal("promoting a production release")
	}
}

// Acceptance (protection): share links are signed, expiring tokens for the
// preview's hostname; the edge sends anonymous visitors to sign in, and a
// signed-in team member back with a token; nobody else gets one.
func TestShareLinksAndEdgeAuth(t *testing.T) {
	e := newPreviewEnv(t)
	if _, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Number: 5, Base: e.repo}); err != nil {
		t.Fatal(err)
	}
	prev := e.previewOf(5)
	sg, err := previews.LoadSigner(e.ctx, e.store)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := e.alice.do("POST", "/environments/"+prev.ID+"/share-links", map[string]int{"expiresInSeconds": 10}, nil); code != http.StatusBadRequest {
		t.Fatal("a 10 s share link")
	}
	var link struct {
		ID        string    `json:"id"`
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	code, body := e.bob.do("POST", "/environments/"+prev.ID+"/share-links", map[string]int{"expiresInSeconds": 3600}, &link)
	if code != http.StatusCreated || !strings.HasPrefix(link.URL, "https://web-pr-5.preview.test/__ployd/auth?token=") ||
		time.Until(link.ExpiresAt) > time.Hour+time.Minute || time.Until(link.ExpiresAt) < 59*time.Minute {
		t.Fatalf("share link: %d %s", code, body)
	}
	u, _ := url.Parse(link.URL)
	tm := defaultTeam(t, e.alice)
	if h, team, err := sg.Verify(u.Query().Get("token"), time.Now()); err != nil || h != prev.Hostname || team != tm.Id {
		t.Fatalf("token: %s %s %v", h, team, err)
	}
	if _, _, err := sg.Verify(u.Query().Get("token"), time.Now().Add(2*time.Hour)); err == nil {
		t.Fatal("the link does not expire")
	}
	if e.count(`SELECT count(*) FROM share_links WHERE environment_id = $1`, prev.ID) != 1 {
		t.Fatal("share link not recorded")
	}

	auth := e.srv.URL + apiserver.EdgeAuthPath + "?host=" + prev.Hostname + "&return=/dash"
	noFollow := func(c *http.Client) *http.Client {
		cc := *c
		cc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return &cc
	}
	// Anonymous: off to sign in, coming back here afterwards.
	resp, err := noFollow(http.DefaultClient).Get(auth)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/api/v1/auth/github/login?redirect_to=") ||
		!strings.Contains(loc, url.QueryEscape("/api/v1/edge/auth?host=")) {
		t.Fatalf("anonymous: %d %s", resp.StatusCode, loc)
	}
	// A team member: back to the preview with a token for its hostname.
	resp, err = noFollow(e.alice.http).Get(auth)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc = resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://web-pr-5.preview.test/__ployd/auth?token=") ||
		!strings.HasSuffix(loc, "&return=%2Fdash") {
		t.Fatalf("member: %d %s", resp.StatusCode, loc)
	}
	// Someone signed in but not on the team: no token. Unknown hosts: none.
	e.gh.AddUser(fakegh.User{Login: "eve", Email: "eve@else.test", Orgs: []string{"acme"}})
	eve := e.browser()
	eve.signIn("eve", "/")
	if _, err := e.store.Pool.Exec(e.ctx, `DELETE FROM memberships WHERE user_id = (SELECT id FROM users WHERE github_login = 'eve')`); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{auth, e.srv.URL + apiserver.EdgeAuthPath + "?host=evil.test"} {
		resp, err = noFollow(eve.http).Get(target)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("non-member %s: %d %s", target, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
}

// deleteEnvironment refuses production; wakeEnvironment applies the cap.
func TestDeleteAndWakeEnvironment(t *testing.T) {
	e := newPreviewEnv(t)
	prod, _ := e.store.Environments.GetProduction(e.ctx, e.p.Id)
	code, body := e.alice.do("DELETE", "/environments/"+prod.ID, nil, nil)
	if code != http.StatusConflict || errCode(body) != "production_environment" {
		t.Fatalf("delete production: %d %s", code, body)
	}
	if _, err := e.gh.SendPullRequest(e.ctx, fakegh.PullRequest{Number: 6, Base: e.repo}); err != nil {
		t.Fatal(err)
	}
	prev := e.previewOf(6)
	if _, err := e.store.Pool.Exec(e.ctx, `UPDATE environments SET asleep = true, state = 'sleeping' WHERE id = $1`, prev.ID); err != nil {
		t.Fatal(err)
	}
	var got apiv1.Environment
	if code, body := e.bob.do("POST", "/environments/"+prev.ID+"/wake", nil, &got); code != http.StatusAccepted || got.State != "waking" {
		t.Fatalf("wake: %d %s", code, body)
	}
	if code, body := e.bob.do("DELETE", "/environments/"+prev.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete preview: %d %s", code, body)
	}
	e.alice.do("GET", "/environments/"+prev.ID, nil, &got)
	if got.State != "deleted" || e.count(`SELECT count(*) FROM events WHERE type = 'preview.deleted' AND data->>'reason' = 'manual'`) != 1 {
		t.Fatalf("after delete: %+v", got)
	}
	if code, _ := e.bob.do("POST", "/environments/"+prod.ID+"/wake", nil, nil); code != http.StatusConflict {
		t.Fatal("waking production")
	}
}
