// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gh "github.com/google/go-github/v93/github"

	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
	"github.com/thebluefowl/ployd/internal/workflows"
)

// WP-25 b: what the workflow steps ployd and github do. Both are bound to
// the team of the workflow: a project, environment, job or repository of
// another team is "not found", whatever its id. Changes are audited with
// the workflow as the actor.

type wfPlatform struct{ s *Server }

// WorkflowPlatform is what the ployd workflow step acts through.
func (s *Server) WorkflowPlatform() workflows.Platform { return wfPlatform{s} }

func wfCaller(ri workflows.RunInfo) *Caller { return &Caller{Workflow: ri.WorkflowID} }

var errNotInTeam = errors.New("not found in this workflow's team")

func (p wfPlatform) project(ctx context.Context, ri workflows.RunInfo, id string) (db.Project, error) {
	pr, err := p.s.store.Projects.Get(ctx, id)
	if errors.Is(err, db.ErrNotFound) || (err == nil && pr.TeamID != ri.TeamID) {
		return db.Project{}, fmt.Errorf("project %s: %w", id, errNotInTeam)
	}
	return pr, err
}

// Deploy builds the production branch's head, as a push would.
func (p wfPlatform) Deploy(ctx context.Context, ri workflows.RunInfo, projectID string) (map[string]any, error) {
	pr, err := p.project(ctx, ri, projectID)
	if err != nil {
		return nil, workflows.Permanent(err)
	}
	b, err := p.s.createBuild(ctx, wfCaller(ri), pr, pr.ProductionBranch, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"buildId": b.ID, "commitSha": b.CommitSHA}, nil
}

// Rollback serves releaseID in environmentID again.
func (p wfPlatform) Rollback(ctx context.Context, ri workflows.RunInfo, environmentID, releaseID string) (map[string]any, error) {
	env, err := p.s.store.Environments.Get(ctx, environmentID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, workflows.Permanent(fmt.Errorf("environment %s: %w", environmentID, errNotInTeam))
	}
	if err != nil {
		return nil, err
	}
	pr, err := p.project(ctx, ri, env.ProjectID)
	if err != nil {
		return nil, workflows.Permanent(fmt.Errorf("environment %s: %w", environmentID, errNotInTeam))
	}
	res, err := p.s.rollback(ctx, wfCaller(ri), pr, env.ID, releaseID)
	if err != nil {
		return nil, workflows.Permanent(err) // a conflict or a bad release id does not change by waiting
	}
	return map[string]any{"releaseId": res.Release.ID, "previousReleaseId": res.Previous.ID}, nil
}

// RunJob starts a job now. Command jobs run through the operator and are
// not supported here yet.
func (p wfPlatform) RunJob(ctx context.Context, ri workflows.RunInfo, jobID string) (map[string]any, error) {
	job, err := p.s.store.Jobs.Get(ctx, jobID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, workflows.Permanent(fmt.Errorf("job %s: %w", jobID, errNotInTeam))
	}
	if err != nil {
		return nil, err
	}
	pr, err := p.project(ctx, ri, job.ProjectID)
	if err != nil {
		return nil, workflows.Permanent(fmt.Errorf("job %s: %w", jobID, errNotInTeam))
	}
	if job.Type == "command" {
		return nil, workflows.Permanent(errors.New("command jobs cannot be run from a workflow yet"))
	}
	if p.s.cfg.Jobs == nil {
		return nil, workflows.Permanent(errors.New("jobs are off on this install"))
	}
	run, err := p.s.cfg.Jobs.Start(ctx, job.ID, jobs.TriggerManual, jobs.Actor{Type: "workflow", ID: ri.WorkflowID, Name: "workflow"})
	if err != nil {
		return nil, err
	}
	p.s.audit(ctx, p.s.store.Repos, wfCaller(ri), pr.TeamID, "job.run", "job", job.ID,
		map[string]any{"name": job.Name, "runId": run.ID, "status": run.Status})
	return map[string]any{"runId": run.ID, "status": run.Status}, nil
}

// GitHubIssues is what the github workflow step needs beyond GitHub; the
// App client implements it.
type GitHubIssues interface {
	CreateIssue(ctx context.Context, installationID int64, owner, name, title, body string, labels []string) (number int, url string, err error)
	CommentIssue(ctx context.Context, installationID int64, owner, name string, number int, body string) (url string, err error)
	CommitStatus(ctx context.Context, installationID int64, owner, name, sha, state, context, description, targetURL string) error
}

type wfGitHub struct {
	s *Server
	g GitHubIssues
}

// WorkflowGitHub is what the github workflow step acts through; nil when
// the GitHub client cannot (no App configured).
func (s *Server) WorkflowGitHub() workflows.GitHubOps {
	g, ok := s.gh.(GitHubIssues)
	if !ok {
		return nil
	}
	return wfGitHub{s, g}
}

// repo finds the installation of a project of the team whose repository
// is "owner/name". A repository the team has no project for is refused.
func (w wfGitHub) repo(ctx context.Context, ri workflows.RunInfo, repo string) (int64, string, string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return 0, "", "", workflows.Permanent(errors.New(`repo must be "owner/name"`))
	}
	p, err := w.s.store.Projects.ByTeamRepo(ctx, ri.TeamID, owner, name)
	if errors.Is(err, db.ErrNotFound) {
		return 0, "", "", workflows.Permanent(fmt.Errorf("repository %s is not one of this team's projects' repositories", repo))
	}
	return p.RepoInstallationID, p.RepoOwner, p.RepoName, err
}

func (w wfGitHub) CreateIssue(ctx context.Context, ri workflows.RunInfo, repo, title, body string, labels []string) (map[string]any, error) {
	inst, owner, name, err := w.repo(ctx, ri, repo)
	if err != nil {
		return nil, err
	}
	n, url, err := w.g.CreateIssue(ctx, inst, owner, name, title, body, labels)
	if err != nil {
		return nil, err
	}
	w.s.audit(ctx, w.s.store.Repos, wfCaller(ri), ri.TeamID, "github.issue.create", "repository", repo, map[string]any{"number": n})
	return map[string]any{"number": n, "url": url}, nil
}

func (w wfGitHub) Comment(ctx context.Context, ri workflows.RunInfo, repo string, number int, body string) (map[string]any, error) {
	inst, owner, name, err := w.repo(ctx, ri, repo)
	if err != nil {
		return nil, err
	}
	url, err := w.g.CommentIssue(ctx, inst, owner, name, number, body)
	if err != nil {
		return nil, err
	}
	w.s.audit(ctx, w.s.store.Repos, wfCaller(ri), ri.TeamID, "github.comment.create", "repository", repo, map[string]any{"number": number})
	return map[string]any{"url": url}, nil
}

func (w wfGitHub) CommitStatus(ctx context.Context, ri workflows.RunInfo, repo, sha, state, name, description, targetURL string) (map[string]any, error) {
	inst, owner, rname, err := w.repo(ctx, ri, repo)
	if err != nil {
		return nil, err
	}
	if !shaRE.MatchString(sha) {
		return nil, workflows.Permanent(errors.New("sha must be 40 lowercase hex characters"))
	}
	if name == "" {
		name = "ployd/workflow"
	}
	if err := w.g.CommitStatus(ctx, inst, owner, rname, sha, state, name, description, targetURL); err != nil {
		return nil, err
	}
	w.s.audit(ctx, w.s.store.Repos, wfCaller(ri), ri.TeamID, "github.status.create", "repository", repo, map[string]any{"sha": sha, "state": state})
	return map[string]any{"state": state}, nil
}

func (c *githubClient) CreateIssue(ctx context.Context, installationID int64, owner, name, title, body string, labels []string) (int, string, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return 0, "", err
	}
	is, _, err := cl.Issues.Create(ctx, owner, name, gh.CreateIssueRequest{Title: title, Body: &body, Labels: labels})
	if err != nil {
		return 0, "", fmt.Errorf("create issue: %w", err)
	}
	return is.GetNumber(), is.GetHTMLURL(), nil
}

func (c *githubClient) CommentIssue(ctx context.Context, installationID int64, owner, name string, number int, body string) (string, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return "", err
	}
	cm, _, err := cl.Issues.CreateComment(ctx, owner, name, number, gh.IssueCommentRequest{Body: body})
	if err != nil {
		return "", fmt.Errorf("comment: %w", err)
	}
	return cm.GetHTMLURL(), nil
}

func (c *githubClient) CommitStatus(ctx context.Context, installationID int64, owner, name, sha, state, statusContext, description, targetURL string) error {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return err
	}
	st := gh.RepoStatus{State: &state, Context: &statusContext}
	if description != "" {
		st.Description = &description
	}
	if targetURL != "" {
		st.TargetURL = &targetURL
	}
	if _, _, err := cl.Repositories.CreateStatus(ctx, owner, name, sha, st); err != nil {
		return fmt.Errorf("commit status: %w", err)
	}
	return nil
}
