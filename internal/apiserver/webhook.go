// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	gh "github.com/google/go-github/v93/github"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/previews"
)

// maxWebhookBody bounds a webhook delivery (GitHub caps payloads at 25 MB;
// a push with thousands of commits stays far below this).
const maxWebhookBody = 10 << 20

// GithubWebhook implements POST /github/webhook. The signature
// (X-Hub-Signature-256, HMAC-SHA256 with the App's webhook secret) is
// checked before anything else; a bad or missing one is 401. A push to a
// project's production branch queues one build when auto-deploy is not
// paused; a push to a project's preview branch (preview mode branch) and a
// pull request opened, reopened or pushed to (mode pr) create or update a
// preview and queue its build; a closed pull request or a deleted preview
// branch deletes the preview (WP-12). Every other event is accepted and
// ignored.
func (s *Server) GithubWebhook(w http.ResponseWriter, r *http.Request, params apiv1.GithubWebhookParams) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "cannot read body")
		return
	}
	if s.cfg.WebhookSecret == "" ||
		gh.ValidateSignature(params.XHubSignature256, body, []byte(s.cfg.WebhookSecret)) != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid webhook signature")
		return
	}
	var builds []string
	switch params.XGitHubEvent {
	case "push":
		var ev gh.PushEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid push payload")
			return
		}
		builds, err = s.handlePush(r.Context(), params.XGitHubDelivery, &ev)
		if err != nil {
			s.fail(w, r, err)
			return
		}
	case "pull_request":
		var ev gh.PullRequestEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid pull_request payload")
			return
		}
		builds, err = s.handlePullRequest(r.Context(), params.XGitHubDelivery, &ev)
		if err != nil {
			s.fail(w, r, err)
			return
		}
	default:
		s.log.Debug("github webhook ignored", "event", params.XGitHubEvent, "delivery", params.XGitHubDelivery)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"builds": nonNil(builds)})
}

const zeroSHA = "0000000000000000000000000000000000000000"

// handlePush queues a build for every project of the repository whose
// production branch was pushed and whose auto-deploy is not paused. The
// delivery id is recorded in the same transaction, so GitHub retrying a
// delivery never queues a second build.
func (s *Server) handlePush(ctx context.Context, delivery string, ev *gh.PushEvent) ([]string, error) {
	branch, ok := strings.CutPrefix(ev.GetRef(), "refs/heads/")
	sha := ev.GetAfter()
	if ok && ev.GetDeleted() {
		return nil, s.branchDeleted(ctx, delivery, ev, branch)
	}
	if !ok || sha == "" || sha == zeroSHA || !shaRE.MatchString(sha) {
		return nil, nil
	}
	domain, err := s.previewDomain(ctx)
	if err != nil {
		return nil, err
	}
	repo := ev.GetRepo()
	owner := repo.GetOwner().GetLogin()
	if owner == "" {
		owner = repo.GetOwner().GetName()
	}
	installation := ev.GetInstallation().GetID()
	pusher := ev.GetPusher().GetLogin()
	if pusher == "" {
		pusher = ev.GetPusher().GetName()
	}
	if pusher == "" {
		pusher = ev.GetSender().GetLogin()
	}
	var msg *string
	if m := ev.GetHeadCommit().GetMessage(); m != "" {
		if len(m) > 1000 {
			m = m[:1000]
		}
		msg = &m
	}
	var ids []string
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		ids = nil
		if delivery != "" {
			fresh, err := rp.GithubDeliveries().Record(ctx, delivery, "push")
			if err != nil || !fresh {
				return err
			}
		}
		projects, err := rp.Projects.ListByRepo(ctx, installation, owner, repo.GetName())
		if err != nil {
			return err
		}
		for _, p := range projects {
			if p.ProductionBranch != branch {
				ref := previews.Ref{Branch: branch, SHA: sha}
				if !previews.Wanted(p, ref) {
					continue
				}
				id, err := s.previewBuild(ctx, rp, p, domain, ref, msg, "push", pusher)
				if err != nil {
					return err
				}
				if id != "" {
					ids = append(ids, id)
				}
				continue
			}
			if p.AutoDeployPaused {
				s.log.Info("push ignored: auto-deploy paused", "project", p.ID, "sha", sha)
				continue
			}
			b, err := rp.Builds.Create(ctx, db.Build{ProjectID: p.ID, CommitSHA: sha, CommitMessage: msg,
				Branch: branch, Trigger: "push", TriggeredBy: optString(pusher)})
			if err != nil {
				return err
			}
			ids = append(ids, b.ID)
		}
		return nil
	})
	return ids, err
}

// previewBuild creates or updates the preview of ref and queues its build
// (a fork's waits for approval). It returns the build id, or "" when the
// install has no domain for previews.
func (s *Server) previewBuild(ctx context.Context, rp *db.Repos, p db.Project, domain string, ref previews.Ref,
	msg *string, trigger, by string) (string, error) {
	// A savepoint, so a refused insert (hostname taken) does not abort the
	// delivery's transaction and the other projects' builds still commit.
	if _, err := rp.DB().Exec(ctx, `SAVEPOINT preview_ensure`); err != nil {
		return "", err
	}
	if _, _, err := previews.Ensure(ctx, rp, p, domain, ref, s.now()); err != nil {
		if _, rerr := rp.DB().Exec(ctx, `ROLLBACK TO SAVEPOINT preview_ensure`); rerr != nil {
			return "", rerr
		}
		if errors.Is(err, previews.ErrNoDomain) {
			s.log.Info("no preview: the install has no domain", "project", p.ID)
			return "", nil
		}
		if errors.Is(err, db.ErrConflict) {
			s.log.Warn("no preview: its hostname is taken", "project", p.ID, "branch", ref.Branch)
			return "", nil
		}
		return "", err
	}
	if _, err := rp.DB().Exec(ctx, `RELEASE SAVEPOINT preview_ensure`); err != nil {
		return "", err
	}
	status := "queued"
	if ref.FromFork {
		status = "awaiting_approval"
	}
	b, err := rp.Builds.Create(ctx, db.Build{ProjectID: p.ID, CommitSHA: ref.SHA, CommitMessage: msg, Branch: ref.Branch,
		PRNumber: ref.PR, FromFork: ref.FromFork, Status: status, Trigger: trigger, TriggeredBy: optString(by)})
	if err != nil {
		return "", err
	}
	if ref.FromFork {
		if _, err := rp.DB().Exec(ctx, `UPDATE builds SET approval = 'required' WHERE id = $1`, b.ID); err != nil {
			return "", err
		}
	}
	return b.ID, nil
}

// handlePullRequest keeps the previews of a pull request (preview mode
// pr): opened, reopened and synchronize create or update the preview and
// queue a build of the head commit; closed deletes it. A pull request
// from a fork builds only once someone with deploy:preview approves it
// (approveBuild), and never with the project's env.
func (s *Server) handlePullRequest(ctx context.Context, delivery string, ev *gh.PullRequestEvent) ([]string, error) {
	action := ev.GetAction()
	switch action {
	case "opened", "reopened", "synchronize", "closed":
	default:
		return nil, nil
	}
	pr := ev.GetPullRequest()
	n := ev.GetNumber()
	if n == 0 {
		n = pr.GetNumber()
	}
	sha := pr.GetHead().GetSHA()
	if n <= 0 || (action != "closed" && !shaRE.MatchString(sha)) {
		return nil, nil
	}
	base := ev.GetRepo()
	head := pr.GetHead().GetRepo()
	fork := head == nil || !strings.EqualFold(head.GetFullName(), base.GetFullName())
	ref := previews.Ref{PR: &n, Branch: pr.GetHead().GetRef(), FromFork: fork, SHA: sha}
	var msg *string
	if t := pr.GetTitle(); t != "" {
		if len(t) > 1000 {
			t = t[:1000]
		}
		msg = &t
	}
	author := pr.GetUser().GetLogin()
	domain, err := s.previewDomain(ctx)
	if err != nil {
		return nil, err
	}
	set := s.PreviewSettings(ctx)
	var ids []string
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		ids = nil
		if delivery != "" {
			fresh, err := rp.GithubDeliveries().Record(ctx, delivery, "pull_request")
			if err != nil || !fresh {
				return err
			}
		}
		projects, err := rp.Projects.ListByRepo(ctx, ev.GetInstallation().GetID(), base.GetOwner().GetLogin(), base.GetName())
		if err != nil {
			return err
		}
		for _, p := range projects {
			if action == "closed" {
				e, err := previews.Find(ctx, rp, p.ID, ref)
				if errors.Is(err, db.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if _, err := previews.Delete(ctx, rp.DB(), e.ID, "pr_closed", db.EventActor{Type: "github", ID: author}, set); err != nil {
					return err
				}
				continue
			}
			if !previews.Wanted(p, ref) {
				continue
			}
			id, err := s.previewBuild(ctx, rp, p, domain, ref, msg, "pull_request", author)
			if err != nil {
				return err
			}
			if id != "" {
				ids = append(ids, id)
			}
		}
		return nil
	})
	return ids, err
}

// branchDeleted deletes the branch previews of a deleted branch.
func (s *Server) branchDeleted(ctx context.Context, delivery string, ev *gh.PushEvent, branch string) error {
	repo := ev.GetRepo()
	owner := repo.GetOwner().GetLogin()
	if owner == "" {
		owner = repo.GetOwner().GetName()
	}
	set := s.PreviewSettings(ctx)
	return s.store.WithTx(ctx, func(rp *db.Repos) error {
		if delivery != "" {
			fresh, err := rp.GithubDeliveries().Record(ctx, delivery, "push")
			if err != nil || !fresh {
				return err
			}
		}
		projects, err := rp.Projects.ListByRepo(ctx, ev.GetInstallation().GetID(), owner, repo.GetName())
		if err != nil {
			return err
		}
		for _, p := range projects {
			e, err := previews.Find(ctx, rp, p.ID, previews.Ref{Branch: branch})
			if errors.Is(err, db.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if _, err := previews.Delete(ctx, rp.DB(), e.ID, "branch_deleted",
				db.EventActor{Type: "github", ID: ev.GetSender().GetLogin()}, set); err != nil {
				return err
			}
		}
		return nil
	})
}
