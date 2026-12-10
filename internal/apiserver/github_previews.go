// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"net/http"

	gh "github.com/google/go-github/v93/github"

	"github.com/thebluefowl/ployd/internal/previews"
)

// PreviewGitHub returns the client's previews.GitHub (Deployments, PR
// comments, commit statuses), or nil when g is not this package's client.
func PreviewGitHub(g GitHub) previews.GitHub {
	if c, ok := g.(*githubClient); ok {
		return c
	}
	return nil
}

var _ previews.GitHub = (*githubClient)(nil)

func (c *githubClient) CreateDeployment(ctx context.Context, inst int64, owner, repo, ref, environment, desc string) (int64, error) {
	cl, err := c.installClient(ctx, inst)
	if err != nil {
		return 0, err
	}
	d, _, err := cl.Repositories.CreateDeployment(ctx, owner, repo, gh.DeploymentRequest{Ref: ref,
		Environment: &environment, Description: &desc, AutoMerge: new(false), RequiredContexts: []string{},
		TransientEnvironment: new(true), ProductionEnvironment: new(false)})
	if err != nil {
		return 0, err
	}
	return d.GetID(), nil
}

func (c *githubClient) SetDeploymentStatus(ctx context.Context, inst int64, owner, repo string, id int64, state, envURL, desc string) error {
	cl, err := c.installClient(ctx, inst)
	if err != nil {
		return err
	}
	req := gh.DeploymentStatusRequest{State: state, Description: &desc}
	if envURL != "" {
		req.EnvironmentURL = &envURL
	}
	_, _, err = cl.Repositories.CreateDeploymentStatus(ctx, owner, repo, id, req)
	return err
}

func (c *githubClient) UpsertComment(ctx context.Context, inst int64, owner, repo string, pr int, id int64, body string) (int64, error) {
	cl, err := c.installClient(ctx, inst)
	if err != nil {
		return 0, err
	}
	if id != 0 {
		cm, _, err := cl.Issues.UpdateComment(ctx, owner, repo, id, gh.IssueCommentRequest{Body: body})
		if err == nil {
			return cm.GetID(), nil
		}
		if !isStatus(err, http.StatusNotFound) {
			return 0, err
		}
		// Deleted on GitHub: post a new one.
	}
	cm, _, err := cl.Issues.CreateComment(ctx, owner, repo, pr, gh.IssueCommentRequest{Body: body})
	if err != nil {
		return 0, err
	}
	return cm.GetID(), nil
}

func (c *githubClient) SetCommitStatus(ctx context.Context, inst int64, owner, repo, sha, state, targetURL, desc, statusContext string) error {
	cl, err := c.installClient(ctx, inst)
	if err != nil {
		return err
	}
	st := gh.RepoStatus{State: &state, Description: &desc, Context: &statusContext}
	if targetURL != "" {
		st.TargetURL = &targetURL
	}
	_, _, err = cl.Repositories.CreateStatus(ctx, owner, repo, sha, st)
	return err
}
