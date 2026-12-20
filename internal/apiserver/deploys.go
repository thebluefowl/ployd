// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

// ListEnvironments implements GET /projects/{project}/environments (one
// page: production plus the project's previews).
func (s *Server) ListEnvironments(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId, params apiv1.ListEnvironmentsParams) {
	es, err := s.store.Environments.ListByProject(r.Context(), targetFrom(r).Project.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.Environment{}
	for _, e := range es {
		if params.Kind != nil && string(*params.Kind) != e.Kind {
			continue
		}
		out = append(out, s.envToAPI(r.Context(), e))
	}
	writeJSON(w, http.StatusOK, apiv1.EnvironmentList{Items: out})
}

// GetEnvironment implements GET /environments/{environment}.
func (s *Server) GetEnvironment(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	writeJSON(w, http.StatusOK, s.envToAPI(r.Context(), *targetFrom(r).Env))
}

// envToAPI is envToAPI with countsTowardCap: an awake preview whose
// release is a server app.
func (s *Server) envToAPI(ctx context.Context, e db.Environment) apiv1.Environment {
	out := envToAPI(e)
	if e.Kind != "preview" || e.Asleep || e.State == "deleted" || e.CurrentReleaseID == nil {
		return out
	}
	if rel, err := s.store.Releases.Get(ctx, *e.CurrentReleaseID); err == nil && (rel.Workload == "node-server" || rel.Workload == "image") {
		out.CountsTowardCap = new(true)
	}
	return out
}

func (s *Server) commitOf(ctx context.Context, buildID *string, cache map[string]string) string {
	if buildID == nil {
		return ""
	}
	if sha, ok := cache[*buildID]; ok {
		return sha
	}
	sha := ""
	if b, err := s.store.Builds.Get(ctx, *buildID); err == nil {
		sha = b.CommitSHA
	}
	if cache != nil {
		cache[*buildID] = sha
	}
	return sha
}

// ListReleases implements GET /environments/{environment}/releases.
func (s *Server) ListReleases(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId, params apiv1.ListReleasesParams) {
	ctx := r.Context()
	env := *targetFrom(r).Env
	rs, next, err := s.store.Releases.ListByEnvironment(ctx, env.ID, page(params.Cursor, params.Limit))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	shas := map[string]string{}
	out := make([]apiv1.Release, len(rs))
	for i, rel := range rs {
		out[i] = releaseToAPI(rel, env, s.commitOf(ctx, rel.BuildID, shas))
	}
	writeJSON(w, http.StatusOK, apiv1.ReleaseList{Items: out, NextCursor: optString(next)})
}

// GetRelease implements GET /releases/{release}.
func (s *Server) GetRelease(w http.ResponseWriter, r *http.Request, _ apiv1.ReleaseId) {
	t := targetFrom(r)
	writeJSON(w, http.StatusOK, releaseToAPI(*t.Release, *t.Env, s.commitOf(r.Context(), t.Release.BuildID, nil)))
}

// UpdateRelease implements PATCH /releases/{release}: pin or unpin (a
// pinned release is kept by garbage collection).
func (s *Server) UpdateRelease(w http.ResponseWriter, r *http.Request, _ apiv1.ReleaseId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.UpdateReleaseJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Releases.SetPinned(ctx, t.Release.ID, in.Pinned); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "release", t.Release.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "release.pin", "release", t.Release.ID,
			map[string]any{"pinned": in.Pinned})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rel := *t.Release
	rel.Pinned = in.Pinned
	writeJSON(w, http.StatusOK, releaseToAPI(rel, *t.Env, s.commitOf(ctx, rel.BuildID, nil)))
}

// RollbackResult is what Rollback did.
type RollbackResult struct {
	Release          db.Release
	Environment      db.Environment
	Previous         db.Release
	AutoDeployPaused bool
}

// Rollback makes a new release (source=rollback) in env that serves
// target's artifact with today's env values (UC1), points env at it,
// pauses auto-deploy on production, and writes the outbox rows (release,
// environment, project) and a release.rolled_back event, in one
// transaction.
func (s *Server) Rollback(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.RollbackJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.ReleaseId == "" {
		s.fail(w, r, errBadRequest("releaseId is required"))
		return
	}
	res, err := s.rollback(ctx, c, *t.Project, t.Env.ID, in.ReleaseId)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, releaseToAPI(res.Release, res.Environment, s.commitOf(ctx, res.Release.BuildID, nil)))
}

func (s *Server) rollback(ctx context.Context, c *Caller, p db.Project, envID, targetID string) (RollbackResult, error) {
	var res RollbackResult
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		env, err := rp.Environments.GetForUpdate(ctx, envID)
		if err != nil {
			return err
		}
		target, err := rp.Releases.Get(ctx, targetID)
		if errors.Is(err, db.ErrNotFound) || (err == nil && target.EnvironmentID != env.ID) {
			return errConflict("release_not_in_environment", "release "+targetID+" is not a release of this environment")
		}
		if err != nil {
			return err
		}
		if env.CurrentReleaseID == nil {
			return errConflict("conflict", "the environment has no current release to roll back from")
		}
		if *env.CurrentReleaseID == target.ID {
			return errConflict("conflict", "release "+targetID+" is already current")
		}
		prev, err := rp.Releases.Get(ctx, *env.CurrentReleaseID)
		if err != nil {
			return err
		}
		origin := target.ManifestReleaseID()
		rel, err := rp.Releases.Create(ctx, db.Release{EnvironmentID: env.ID, BuildID: target.BuildID, Source: "rollback",
			RolledBackFrom: &origin, Workload: target.Workload, ResolvedConfig: target.ResolvedConfig,
			ImageRef: target.ImageRef, Port: target.Port, HealthPath: target.HealthPath,
			StaticManifestKey: target.StaticManifestKey, RouteTimeoutSeconds: target.RouteTimeoutSeconds,
			Framework: target.Framework,
			// UC1: a rollback keeps today's env values; only the artifact changes.
			EnvSnapshotHash: prev.EnvSnapshotHash, CreatedBy: optString(c.ActorID())})
		if err != nil {
			return err
		}
		if err := rp.Environments.SetCurrentRelease(ctx, env.ID, rel.ID); err != nil {
			return err
		}
		env.CurrentReleaseID = &rel.ID
		paused := env.Kind == "production"
		if paused {
			if err := rp.Projects.SetAutoDeployPaused(ctx, p.ID, true); err != nil {
				return err
			}
		}
		for _, o := range [][2]string{{"release", rel.ID}, {"environment", env.ID}, {"project", p.ID}} {
			if _, err := rp.Outbox.Enqueue(ctx, o[0], o[1]); err != nil {
				return err
			}
		}
		envChanged := target.EnvSnapshotHash != nil && prev.EnvSnapshotHash != nil &&
			*target.EnvSnapshotHash != *prev.EnvSnapshotHash
		if _, err := rp.Events.Insert(ctx, db.Event{Type: "release.rolled_back", TeamID: p.TeamID, ProjectID: &p.ID,
			EnvironmentID: &env.ID, Actor: c.Actor(), Data: map[string]any{
				"releaseId": rel.ID, "rolledBackFrom": origin, "previousReleaseId": prev.ID,
				"autoDeployPaused": paused, "envChanged": envChanged,
			}}); err != nil {
			return err
		}
		if err := s.auditTx(ctx, rp, c, p.TeamID, "release.rollback", "environment", env.ID, map[string]any{
			"release": rel.ID, "rolledBackFrom": origin, "previous": prev.ID,
			"autoDeployPaused": strconv.FormatBool(paused)}); err != nil {
			return err
		}
		res = RollbackResult{Release: rel, Environment: env, Previous: prev, AutoDeployPaused: paused}
		return nil
	})
	return res, err
}
