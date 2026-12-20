// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"net/http"
	"strings"
	"testing"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
)

// WP-26: preview from an upload and from the repository, the .env import
// (VERCEL_* skipped, values sealed and never in a response), and the pull
// request only when the project's owner opted into GitHub write access.
func TestVercelImport(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	e.gh.SetFiles(repo, "main", "Initial", map[string][]byte{
		"vercel.json":  []byte(`{"crons":[{"path":"/api/cron/a","schedule":"0 * * * *"}],"regions":["iad1"]}`),
		"package.json": []byte(`{"dependencies":{"next":"14.2.0"}}`),
	})
	alice := e.signedIn("alice")
	bob := e.signedIn("bob") // Developer: no project:admin
	p := e.createProject(alice, defaultTeam(t, alice).Id, repo, inst)
	base := "/projects/" + p.Id + "/import/vercel"

	var prev apiv1.VercelImportPreview
	code, b := alice.do("POST", base+"/preview", apiv1.VercelImportInput{FromRepo: new(true),
		Dotenv: new("A=1\nVERCEL_URL=x\nSECRET_TOKEN=hunter2\n")}, &prev)
	if code != http.StatusOK || !strings.Contains(prev.PloydToml, `framework = "nextjs"`) ||
		!strings.Contains(prev.PloydToml, `path = "/api/cron/a"`) || len(prev.Warnings) != 1 ||
		strings.Join(prev.EnvKeys, ",") != "A,SECRET_TOKEN" || strings.Join(prev.SkippedEnvKeys, ",") != "VERCEL_URL" {
		t.Fatalf("preview: %d %s", code, b)
	}
	if strings.Contains(string(b), "hunter2") {
		t.Fatal("the preview leaks a value")
	}
	if code, b := alice.do("POST", base+"/preview", apiv1.VercelImportInput{}, nil); code != http.StatusBadRequest {
		t.Fatalf("preview without a source: %d %s", code, b)
	}
	if code, b := alice.do("POST", base+"/preview", apiv1.VercelImportInput{VercelJson: new(`{`)}, nil); code != http.StatusBadRequest {
		t.Fatalf("preview of bad JSON: %d %s", code, b)
	}
	if code, b := bob.do("POST", base+"/preview", apiv1.VercelImportInput{FromRepo: new(true)}, nil); code != http.StatusForbidden {
		t.Fatalf("developer preview: %d %s", code, b)
	}

	var res struct{ Created, Updated, Skipped, Warnings []string }
	code, b = alice.do("POST", base+"/env-vars", map[string]any{"dotenv": "A=1\nVERCEL_URL=x\nSECRET_TOKEN=hunter2\n"}, &res)
	if code != http.StatusOK || strings.Join(res.Created, ",") != "A,SECRET_TOKEN" || len(res.Warnings) != 1 {
		t.Fatalf("env import: %d %s", code, b)
	}
	if strings.Contains(string(b), "hunter2") {
		t.Fatal("the env import response leaks a value")
	}
	all, _ := e.store.EnvVars.ListWithValues(e.ctx, p.Id)
	if len(all) != 2 || all[0].Scope != "production" || all[0].Kind != "runtime" {
		t.Fatalf("stored: %+v", all)
	}
	if code, b := bob.do("POST", base+"/env-vars", map[string]any{"dotenv": "B=1"}, nil); code != http.StatusForbidden {
		t.Fatalf("developer env import: %d %s", code, b)
	}

	// The pull request needs the opt-in.
	in := apiv1.VercelImportInput{FromRepo: new(true)}
	code, b = alice.do("POST", base+"/pull-request", in, nil)
	if code != http.StatusForbidden || errCode(b) != "github_write_disabled" {
		t.Fatalf("pull request without opt-in: %d %s", code, b)
	}
	if code, b := alice.do("PATCH", "/projects/"+p.Id, apiv1.ProjectUpdate{GithubWriteAccess: new(true)}, &p); code != http.StatusOK ||
		p.GithubWriteAccess == nil || !*p.GithubWriteAccess {
		t.Fatalf("opt in: %d %s", code, b)
	}
	var pr struct {
		Number int
		URL    string
		Branch string
	}
	if code, b := alice.do("POST", base+"/pull-request", in, &pr); code != http.StatusCreated || pr.Number != 1 {
		t.Fatalf("pull request: %d %s", code, b)
	}
	if _, ok := e.gh.CommitAt(repo, e.gh.Head(repo, "main")); !ok || string(commitFile(e, repo, "main", "ployd.toml")) != "" {
		t.Fatal("the pull request wrote to main before the merge")
	}
	if _, err := e.gh.MergePull(repo, pr.Number); err != nil {
		t.Fatal(err)
	}
	if got := string(commitFile(e, repo, "main", "ployd.toml")); got != prev.PloydToml {
		t.Fatalf("merged ployd.toml:\n%s\nwant\n%s", got, prev.PloydToml)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'project.vercel_import_pr'`); n != 1 {
		t.Fatalf("pull request audited %d times", n)
	}
}

func commitFile(e *env, repo *fakegh.Repo, branch, path string) []byte {
	c, _ := e.gh.CommitAt(repo, e.gh.Head(repo, branch))
	return c.Files[path]
}

// The real GitHub client against the fake: read a file, open the PR (no
// Postgres needed).
func TestOpenPullRequestAgainstFake(t *testing.T) {
	f := fakegh.New(fakegh.Options{})
	t.Cleanup(f.Close)
	repo := f.AddRepo("acme", "web")
	inst := f.AddInstallation("acme", repo)
	f.SetFiles(repo, "main", "Initial", map[string][]byte{"vercel.json": []byte("{}")})
	c, err := apiserver.NewGitHub(apiserver.GitHubConfig{APIURL: f.URL, WebURL: f.URL, AppID: f.AppID(), PrivateKeyPEM: f.PrivateKeyPEM()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if b, err := c.FileContent(ctx, inst.ID, "acme", "web", "main", "vercel.json"); err != nil || string(b) != "{}" {
		t.Fatalf("FileContent: %q %v", b, err)
	}
	if _, err := c.FileContent(ctx, inst.ID, "acme", "web", "main", "ployd.toml"); err == nil {
		t.Fatal("missing file read")
	}
	spec := apiserver.PullRequestSpec{Base: "main", Branch: "ployd/import-vercel", Path: "ployd.toml", Content: []byte("x = 1\n"), Message: "m", Title: "t"}
	pr, err := c.OpenPullRequest(ctx, inst.ID, "acme", "web", spec)
	if err != nil || pr.Number != 1 || pr.Branch != "ployd/import-vercel" {
		t.Fatalf("OpenPullRequest: %+v %v", pr, err)
	}
	if pr, err = c.OpenPullRequest(ctx, inst.ID, "acme", "web", spec); err != nil || pr.Branch != "ployd/import-vercel-2" {
		t.Fatalf("second: %+v %v", pr, err)
	}
}
