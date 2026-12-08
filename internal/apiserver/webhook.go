// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	gh "github.com/google/go-github/v93/github"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

// maxWebhookBody bounds a webhook delivery (GitHub caps payloads at 25 MB;
// a push with thousands of commits stays far below this).
const maxWebhookBody = 10 << 20

// GithubWebhook implements POST /github/webhook. The signature
// (X-Hub-Signature-256, HMAC-SHA256 with the App's webhook secret) is
// checked before anything else; a bad or missing one is 401. A push to a
// project's production branch queues one build when auto-deploy is not
// paused. Every other event is accepted and ignored.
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
	if !ok || ev.GetDeleted() || sha == "" || sha == zeroSHA || !shaRE.MatchString(sha) {
		return nil, nil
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
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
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
				continue // preview builds come with WP-12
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
