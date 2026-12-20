// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"regexp"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ListBuilds implements GET /projects/{project}/builds.
func (s *Server) ListBuilds(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId, params apiv1.ListBuildsParams) {
	f := db.BuildFilter{Branch: deref(params.Branch)}
	if params.Status != nil {
		f.Status = string(*params.Status)
	}
	bs, next, err := s.store.Builds.ListByProjectFiltered(r.Context(), targetFrom(r).Project.ID, f,
		page(params.Cursor, params.Limit))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.Build, len(bs))
	for i, b := range bs {
		out[i] = buildToAPI(b)
	}
	writeJSON(w, http.StatusOK, apiv1.BuildList{Items: out, NextCursor: optString(next)})
}

// CreateBuild implements POST /projects/{project}/builds: a manual build
// of a branch, at commitSha or the branch's head. In Phase 1 only the
// production branch builds (previews come with WP-12). It is queued for
// ployd-build like a push, and runs even while auto-deploy is paused.
func (s *Server) CreateBuild(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	var in apiv1.CreateBuildJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Branch != p.ProductionBranch {
		s.fail(w, r, errBadRequest("only the production branch ("+p.ProductionBranch+") can be built in this release"))
		return
	}
	b, err := s.createBuild(ctx, c, p, in.Branch, deref(in.CommitSha))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, buildToAPI(b))
}

// createBuild queues a manual build of branch at sha (the branch's head
// when empty) and audits it as c.
func (s *Server) createBuild(ctx context.Context, c *Caller, p db.Project, branch, sha string) (db.Build, error) {
	if sha == "" {
		head, err := s.gh.BranchHead(ctx, p.RepoInstallationID, p.RepoOwner, p.RepoName, branch)
		if err != nil {
			return db.Build{}, err
		}
		sha = head
	}
	if !shaRE.MatchString(sha) {
		return db.Build{}, errBadRequest("commitSha must be 40 lowercase hex characters")
	}
	var b db.Build
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		b, err = rp.Builds.Create(ctx, db.Build{ProjectID: p.ID, CommitSHA: sha, Branch: branch,
			Trigger: "manual", TriggeredBy: optString(c.ActorID())})
		if err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "build.create", "build", b.ID, map[string]any{"branch": branch, "sha": sha})
	})
	return b, err
}

// GetBuild implements GET /builds/{build}.
func (s *Server) GetBuild(w http.ResponseWriter, r *http.Request, _ apiv1.BuildId) {
	writeJSON(w, http.StatusOK, buildToAPI(*targetFrom(r).Build))
}

// CancelBuild implements POST /builds/{build}/cancel: a build that has not
// ended becomes cancelled; ployd-build sees the status and stops its pod.
func (s *Server) CancelBuild(w http.ResponseWriter, r *http.Request, _ apiv1.BuildId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var b db.Build
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		b, err = rp.Builds.Cancel(ctx, t.Build.ID, s.now())
		if errors.Is(err, db.ErrNotCancellable) {
			return errConflict("build_not_cancellable", "the build already ended")
		}
		if err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "build.cancel", "build", b.ID, nil)
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, buildToAPI(b))
}
