// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github_test

import (
	"context"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	gh "github.com/google/go-github/v93/github"

	fake "github.com/thebluefowl/ployd/internal/fakes/github"
)

const secret = "s3cret"

// receiver is a minimal webhook receiver that verifies signatures the way
// GitHub documents it, independently of the fake's own Sign helper.
type receiver struct {
	mu     sync.Mutex
	events []any
	srv    *httptest.Server
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	rc := &receiver{}
	rc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sig := r.Header.Get("X-Hub-Signature-256")
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(sig), []byte(want)) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		// go-github's own validator must accept it too.
		r2 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body)))
		r2.Header = r.Header.Clone()
		payload, err := gh.ValidatePayload(r2, []byte(secret))
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		ev, err := gh.ParseWebHook(gh.WebHookType(r), payload)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rc.mu.Lock()
		rc.events = append(rc.events, ev)
		rc.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(rc.srv.Close)
	return rc
}

func (rc *receiver) last() any {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if len(rc.events) == 0 {
		return nil
	}
	return rc.events[len(rc.events)-1]
}

func newFake(t *testing.T, rc *receiver) *fake.Server {
	t.Helper()
	opts := fake.Options{WebhookSecret: secret}
	if rc != nil {
		opts.WebhookURL = rc.srv.URL
	}
	f := fake.New(opts)
	t.Cleanup(f.Close)
	return f
}

// Acceptance: the fake sends a signed push that a test receiver verifies.
func TestSignedPushIsVerified(t *testing.T) {
	rc := newReceiver(t)
	f := newFake(t, rc)
	repo := f.AddRepo("acme", "web")
	inst := f.AddInstallation("acme", repo)

	d, err := f.SendPush(context.Background(), fake.Push{Repo: repo, Message: "Add page"})
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if d.StatusCode != http.StatusAccepted {
		t.Fatalf("receiver answered %d", d.StatusCode)
	}
	ev, ok := rc.last().(*gh.PushEvent)
	if !ok {
		t.Fatalf("receiver got %T, want *github.PushEvent", rc.last())
	}
	if ev.GetRef() != "refs/heads/main" || ev.GetRepo().GetFullName() != "acme/web" {
		t.Errorf("ref %q repo %q", ev.GetRef(), ev.GetRepo().GetFullName())
	}
	if ev.GetInstallation().GetID() != inst.ID {
		t.Errorf("installation %d, want %d", ev.GetInstallation().GetID(), inst.ID)
	}
	if ev.GetHeadCommit().GetMessage() != "Add page" || len(ev.GetAfter()) != 40 {
		t.Errorf("head commit %+v after %q", ev.GetHeadCommit(), ev.GetAfter())
	}
}

// Acceptance: the fake sends a signed fork PR that a test receiver verifies.
func TestSignedForkPullRequestIsVerified(t *testing.T) {
	rc := newReceiver(t)
	f := newFake(t, rc)
	repo := f.AddRepo("acme", "web")
	f.AddInstallation("acme", repo)
	fork := f.AddFork(repo, "mallory")

	_, err := f.SendPullRequest(context.Background(), fake.PullRequest{
		Base: repo, Head: fork, Number: 42, HeadRef: "patch-1",
	})
	if err != nil {
		t.Fatalf("pull_request: %v", err)
	}
	ev, ok := rc.last().(*gh.PullRequestEvent)
	if !ok {
		t.Fatalf("receiver got %T, want *github.PullRequestEvent", rc.last())
	}
	pr := ev.GetPullRequest()
	if ev.GetAction() != "opened" || ev.GetNumber() != 42 {
		t.Errorf("action %q number %d", ev.GetAction(), ev.GetNumber())
	}
	if !pr.GetHead().GetRepo().GetFork() || pr.GetHead().GetRepo().GetFullName() != "mallory/web" {
		t.Errorf("head repo %q fork=%v", pr.GetHead().GetRepo().GetFullName(), pr.GetHead().GetRepo().GetFork())
	}
	if pr.GetBase().GetRepo().GetFullName() != "acme/web" || ev.GetRepo().GetFullName() != "acme/web" {
		t.Errorf("base repo %q", pr.GetBase().GetRepo().GetFullName())
	}
	if pr.GetUser().GetLogin() != "mallory" || pr.GetAuthorAssociation() != "CONTRIBUTOR" {
		t.Errorf("author %q association %q", pr.GetUser().GetLogin(), pr.GetAuthorAssociation())
	}
}

func TestWrongSecretIsRejectedByReceiver(t *testing.T) {
	rc := newReceiver(t)
	f := newFake(t, rc)
	f.SetWebhook(rc.srv.URL, "not-the-secret")
	repo := f.AddRepo("acme", "web")
	d, err := f.SendPush(context.Background(), fake.Push{Repo: repo})
	if err == nil || d.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 from receiver, got %d, %v", d.StatusCode, err)
	}
	if len(f.Deliveries()) != 1 {
		t.Errorf("deliveries %d, want 1", len(f.Deliveries()))
	}
}

func TestSignMatchesGitHubExample(t *testing.T) {
	// From GitHub's "Validating webhook deliveries" documentation.
	got := fake.Sign("It's a Secret to Everybody", []byte("Hello, World!"))
	want := "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if got != want {
		t.Fatalf("Sign = %s, want %s", got, want)
	}
}

func TestInstallationEvents(t *testing.T) {
	rc := newReceiver(t)
	f := newFake(t, rc)
	web := f.AddRepo("acme", "web")
	api := f.AddRepo("acme", "api")
	inst := f.AddInstallation("acme", web)

	if _, err := f.SendInstallation(context.Background(), inst, "created"); err != nil {
		t.Fatal(err)
	}
	if ev := rc.last().(*gh.InstallationEvent); ev.GetInstallation().GetID() != inst.ID || len(ev.Repositories) != 1 {
		t.Errorf("installation event %+v", ev)
	}
	if _, err := f.SendInstallationRepositories(context.Background(), inst, []*fake.Repo{api}, nil); err != nil {
		t.Fatal(err)
	}
	ev := rc.last().(*gh.InstallationRepositoriesEvent)
	if ev.GetAction() != "added" || ev.RepositoriesAdded[0].GetFullName() != "acme/api" {
		t.Errorf("installation_repositories %+v", ev)
	}
	if len(inst.Repos) != 2 {
		t.Errorf("installation covers %d repos, want 2", len(inst.Repos))
	}
}

// client returns a go-github client pointed at the fake, authenticated with
// the given bearer token.
func client(t *testing.T, f *fake.Server, tok string) *gh.Client {
	t.Helper()
	base := f.URL + "/"
	c, err := gh.NewClient(gh.WithAuthToken(tok), gh.WithURLs(&base, &base))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAppAuthAndInstallationToken(t *testing.T) {
	f := newFake(t, nil)
	repo := f.AddRepo("acme", "web")
	other := f.AddRepo("acme", "secret")
	inst := f.AddInstallation("acme", repo)
	ctx := context.Background()

	// A JWT signed with the PEM GitHub would hand out works.
	key, err := parsePEM(f.PrivateKeyPEM())
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := fake.SignAppJWT(key, f.AppID(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	app := client(t, f, jwt)
	got, _, err := app.Apps.GetRepositoryInstallation(ctx, "acme", "web")
	if err != nil || got.GetID() != inst.ID {
		t.Fatalf("find installation: %v %v", got.GetID(), err)
	}
	tok, _, err := app.Apps.CreateInstallationToken(ctx, inst.ID, nil)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	if !strings.HasPrefix(tok.GetToken(), "ghs_") || time.Until(tok.GetExpiresAt().Time) < 50*time.Minute {
		t.Errorf("token %q expires %v", tok.GetToken(), tok.GetExpiresAt())
	}

	// A JWT for another app, or no JWT, is refused.
	bad, _ := fake.SignAppJWT(key, f.AppID()+1, time.Now())
	if _, resp, err := client(t, f, bad).Apps.Get(ctx, ""); err == nil || resp.StatusCode != 401 {
		t.Errorf("wrong issuer accepted: %v", err)
	}
	expired, _ := fake.SignAppJWT(key, f.AppID(), time.Now().Add(-time.Hour))
	if _, resp, err := client(t, f, expired).Apps.Get(ctx, ""); err == nil || resp.StatusCode != 401 {
		t.Errorf("expired JWT accepted: %v", err)
	}

	// The installation token reads covered repos and not others.
	ic := client(t, f, tok.GetToken())
	r, _, err := ic.Repositories.Get(ctx, "acme", "web")
	if err != nil || r.GetDefaultBranch() != "main" {
		t.Fatalf("get repo: %v", err)
	}
	if _, resp, err := ic.Repositories.Get(ctx, "acme", other.Name); err == nil || resp.StatusCode != 404 {
		t.Errorf("uncovered repo visible: %v", err)
	}
	// The app JWT is not an installation token.
	if _, resp, err := app.Repositories.Get(ctx, "acme", "web"); err == nil || resp.StatusCode != 401 {
		t.Errorf("JWT accepted as installation token: %v", err)
	}
	// Uninstalling revokes the token.
	f.RemoveInstallation(inst)
	if _, resp, err := ic.Repositories.Get(ctx, "acme", "web"); err == nil || resp.StatusCode != 401 {
		t.Errorf("token survived uninstall: %v", err)
	}
}

func installationClient(t *testing.T, f *fake.Server, inst *fake.Installation) *gh.Client {
	t.Helper()
	tok, _, err := client(t, f, f.AppJWT()).Apps.CreateInstallationToken(context.Background(), inst.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client(t, f, tok.GetToken())
}

func TestStatuses(t *testing.T) {
	f := newFake(t, nil)
	repo := f.AddRepo("acme", "web")
	c := installationClient(t, f, f.AddInstallation("acme", repo))
	ctx := context.Background()
	sha := fake.RandomSHA()

	for _, state := range []string{"pending", "success"} {
		_, _, err := c.Repositories.CreateStatus(ctx, "acme", "web", sha, gh.RepoStatus{
			State: new(state), Context: new("ployd/deploy"), TargetURL: new("https://x.example"),
		})
		if err != nil {
			t.Fatalf("create %s: %v", state, err)
		}
	}
	if _, resp, err := c.Repositories.CreateStatus(ctx, "acme", "web", sha, gh.RepoStatus{State: new("done")}); err == nil || resp.StatusCode != 422 {
		t.Errorf("invalid state accepted: %v", err)
	}
	got := f.Statuses(repo, sha)
	if len(got) != 2 || got[1].State != "success" || got[1].Context != "ployd/deploy" {
		t.Fatalf("statuses %+v", got)
	}
	list, _, err := c.Repositories.ListStatuses(ctx, "acme", "web", sha, nil)
	if err != nil || len(list) != 2 || list[0].GetState() != "success" {
		t.Fatalf("list (newest first) %v %v", list, err)
	}
}

func TestCheckRuns(t *testing.T) {
	f := newFake(t, nil)
	repo := f.AddRepo("acme", "web")
	c := installationClient(t, f, f.AddInstallation("acme", repo))
	ctx := context.Background()
	sha := fake.RandomSHA()

	run, _, err := c.Checks.CreateCheckRun(ctx, "acme", "web", gh.CreateCheckRunOptions{
		Name: "Ployd build", HeadSHA: sha, Status: new("in_progress"),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if run.GetStatus() != "in_progress" {
		t.Errorf("status %q", run.GetStatus())
	}
	if _, resp, err := c.Checks.UpdateCheckRun(ctx, "acme", "web", run.GetID(), gh.UpdateCheckRunOptions{
		Name: "Ployd build", Status: new("completed"),
	}); err == nil || resp.StatusCode != 422 {
		t.Errorf("completed without conclusion accepted: %v", err)
	}
	_, _, err = c.Checks.UpdateCheckRun(ctx, "acme", "web", run.GetID(), gh.UpdateCheckRunOptions{
		Name: "Ployd build", Conclusion: new("success"),
		Output: &gh.CheckRunOutput{Title: new("Built in 9s"), Summary: new("ok")},
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	runs := f.CheckRuns(repo, sha)
	if len(runs) != 1 || runs[0].Status != "completed" || runs[0].Conclusion != "success" || runs[0].Title != "Built in 9s" || runs[0].CompletedAt == nil {
		t.Fatalf("check runs %+v", runs)
	}
	list, _, err := c.Checks.ListCheckRunsForRef(ctx, "acme", "web", sha, nil)
	if err != nil || list.GetTotal() != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
}

func TestRepoPermissions(t *testing.T) {
	f := newFake(t, nil)
	repo := f.AddRepo("acme", "web")
	c := installationClient(t, f, f.AddInstallation("acme", repo))
	f.SetPermission(repo, "alice", fake.PermMaintain)
	ctx := context.Background()

	cases := map[string][2]string{ // login -> {permission, role_name}
		"acme":    {"admin", "admin"},
		"alice":   {"write", "maintain"},
		"mallory": {"read", "read"}, // public repo
	}
	for login, want := range cases {
		p, _, err := c.Repositories.GetPermissionLevel(ctx, "acme", "web", login)
		if err != nil {
			t.Fatalf("%s: %v", login, err)
		}
		if p.GetPermission() != want[0] || p.GetRoleName() != want[1] {
			t.Errorf("%s: %s/%s, want %s/%s", login, p.GetPermission(), p.GetRoleName(), want[0], want[1])
		}
	}
	f.SetPrivate(repo, true)
	p, _, _ := c.Repositories.GetPermissionLevel(ctx, "acme", "web", "mallory")
	if p.GetPermission() != "none" {
		t.Errorf("private repo stranger: %s", p.GetPermission())
	}
}

func parsePEM(b []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("no PEM block")
	}
	return x509.ParsePKCS1PrivateKey(blk.Bytes)
}
