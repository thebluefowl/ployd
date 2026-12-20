// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github_test

import (
	"context"
	"testing"

	gh "github.com/google/go-github/v93/github"

	fake "github.com/thebluefowl/ployd/internal/fakes/github"
)

// A branch, a committed file and a pull request through the REST API, then a
// merge that lands the file on the base branch.
func TestBranchCommitPullRequestMerge(t *testing.T) {
	f := newFake(t, nil)
	repo := f.AddRepo("acme", "web")
	inst := f.AddInstallation("acme", repo)
	base := f.SetFiles(repo, "main", "Initial", map[string][]byte{"vercel.json": []byte("{}")})
	c := installationClient(t, f, inst)
	ctx := context.Background()

	if _, _, _, err := c.Repositories.GetContents(ctx, "acme", "web", "ployd.toml", &gh.RepositoryContentGetOptions{Ref: "main"}); err == nil {
		t.Fatal("missing file read")
	}
	if _, _, err := c.Git.CreateRef(ctx, "acme", "web", gh.CreateRef{Ref: "refs/heads/ployd/import", SHA: base}); err != nil {
		t.Fatalf("create ref: %v", err)
	}
	if _, _, err := c.Git.CreateRef(ctx, "acme", "web", gh.CreateRef{Ref: "refs/heads/ployd/import", SHA: base}); err == nil {
		t.Error("an existing branch was created again")
	}
	msg, br := "Add ployd.toml", "ployd/import"
	if _, _, err := c.Repositories.CreateFile(ctx, "acme", "web", "ployd.toml",
		&gh.RepositoryContentFileOptions{Message: &msg, Content: []byte("[build]\n"), Branch: &br}); err != nil {
		t.Fatalf("create file: %v", err)
	}
	pr, _, err := c.PullRequests.Create(ctx, "acme", "web", gh.CreatePullRequest{Title: &msg, Head: br, Base: "main"})
	if err != nil || pr.GetNumber() != 1 {
		t.Fatalf("pull request: %+v %v", pr, err)
	}
	if _, ok := mainFiles(t, f, repo)["ployd.toml"]; ok {
		t.Fatal("file on main before the merge")
	}
	if _, _, err := c.PullRequests.Merge(ctx, "acme", "web", 1, "", nil); err != nil {
		t.Fatalf("merge: %v", err)
	}
	files := mainFiles(t, f, repo)
	if files["ployd.toml"] != "[build]\n" || files["vercel.json"] != "{}" {
		t.Errorf("main after merge: %v", files)
	}
	if got := f.Pulls(repo); len(got) != 1 || !got[0].Merged {
		t.Errorf("pulls: %+v", got)
	}
}

func mainFiles(t *testing.T, f *fake.Server, repo *fake.Repo) map[string]string {
	t.Helper()
	c, ok := f.CommitAt(repo, f.Head(repo, "main"))
	if !ok {
		t.Fatal("no head commit")
	}
	out := map[string]string{}
	for p, b := range c.Files {
		out[p] = string(b)
	}
	return out
}
