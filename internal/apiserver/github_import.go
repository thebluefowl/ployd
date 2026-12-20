// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	gh "github.com/google/go-github/v93/github"
)

// ErrFileNotFound means the repository has no such file at that ref.
var ErrFileNotFound = errors.New("file not found in the repository")

// PullRequestSpec is one file committed to a new branch and a pull request
// for it (the Vercel import, WP-26). It needs the App's Contents and Pull
// requests write permissions.
type PullRequestSpec struct {
	Base    string // branch the PR targets
	Branch  string // new branch; a numeric suffix is added when it exists
	Path    string
	Content []byte
	Message string // commit message
	Title   string
	Body    string
}

// PullRequestRef is an opened pull request.
type PullRequestRef struct {
	Number int
	URL    string
	Branch string
}

// FileContent returns path at ref (a branch, tag or SHA), or ErrFileNotFound.
func (c *githubClient) FileContent(ctx context.Context, installationID int64, owner, name, ref, path string) ([]byte, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return nil, err
	}
	f, _, _, err := cl.Repositories.GetContents(ctx, owner, name, path, &gh.RepositoryContentGetOptions{Ref: ref})
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return nil, ErrFileNotFound
		}
		return nil, err
	}
	if f == nil {
		return nil, ErrFileNotFound // a directory
	}
	s, err := f.GetContent()
	return []byte(s), err
}

func (c *githubClient) OpenPullRequest(ctx context.Context, installationID int64, owner, name string, in PullRequestSpec) (PullRequestRef, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return PullRequestRef{}, err
	}
	br, _, err := cl.Repositories.GetBranch(ctx, owner, name, in.Base, 0)
	if err != nil {
		return PullRequestRef{}, fmt.Errorf("github: base branch: %w", err)
	}
	head := br.GetCommit().GetSHA()
	branch := in.Branch
	for n := 2; ; n++ {
		_, _, err = cl.Git.CreateRef(ctx, owner, name, gh.CreateRef{Ref: "refs/heads/" + branch, SHA: head})
		if err == nil {
			break
		}
		if !isStatus(err, http.StatusUnprocessableEntity) || n > 9 {
			return PullRequestRef{}, fmt.Errorf("github: create branch: %w", err)
		}
		branch = fmt.Sprintf("%s-%d", in.Branch, n)
	}
	opts := &gh.RepositoryContentFileOptions{Message: &in.Message, Content: in.Content, Branch: &branch}
	if cur, _, _, err := cl.Repositories.GetContents(ctx, owner, name, in.Path, &gh.RepositoryContentGetOptions{Ref: branch}); err == nil && cur != nil {
		opts.SHA = cur.SHA
	}
	if _, _, err := cl.Repositories.CreateFile(ctx, owner, name, in.Path, opts); err != nil {
		return PullRequestRef{}, fmt.Errorf("github: commit %s: %w", in.Path, err)
	}
	pr, _, err := cl.PullRequests.Create(ctx, owner, name, gh.CreatePullRequest{Title: &in.Title, Head: branch, Base: in.Base, Body: &in.Body})
	if err != nil {
		return PullRequestRef{}, fmt.Errorf("github: open pull request: %w", err)
	}
	return PullRequestRef{Number: pr.GetNumber(), URL: pr.GetHTMLURL(), Branch: branch}, nil
}
