// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/thebluefowl/ployd/internal/db"
)

// Target is where a job's request goes: the production environment's
// in-cluster Service, serving ReleaseID.
type Target struct {
	// BaseURL is scheme://host[:port], without a path.
	BaseURL       string
	TeamID        string
	ProjectID     string
	EnvironmentID string
	ReleaseID     string
}

// TargetFunc finds a job's target. An error is recorded on the run.
type TargetFunc func(ctx context.Context, job db.Job) (Target, error)

// ErrNoProduction means the project has no server app in production to
// call yet.
var ErrNoProduction = errors.New("no production release of a server app to call")

// DefaultRouteTimeoutSeconds is a release's route timeout when its plan
// names none (main.md: default 60 s).
const DefaultRouteTimeoutSeconds = 60

// ServiceURL is the default in-cluster address of an environment's
// Service: the operator names it after the Environment CR (the ID with _
// as -) in the team namespace, port 80 (internal/operator/workload).
func ServiceURL(namespace, environmentID string) string {
	return "http://" + strings.ReplaceAll(environmentID, "_", "-") + "." + namespace + ".svc.cluster.local"
}

// ServiceTargets returns the TargetFunc that calls the production
// environment's in-cluster Service. url maps (team namespace, environment
// ID) to a base URL; nil is ServiceURL.
func ServiceTargets(store *db.Store, url func(namespace, environmentID string) string) TargetFunc {
	if url == nil {
		url = ServiceURL
	}
	return func(ctx context.Context, job db.Job) (Target, error) {
		p, err := store.Projects.Get(ctx, job.ProjectID)
		if err != nil {
			return Target{}, err
		}
		team, err := store.Teams.Get(ctx, p.TeamID)
		if err != nil {
			return Target{}, err
		}
		env, err := store.Environments.GetProduction(ctx, p.ID)
		if errors.Is(err, db.ErrNotFound) || (err == nil && env.CurrentReleaseID == nil) {
			return Target{}, ErrNoProduction
		}
		if err != nil {
			return Target{}, err
		}
		rel, err := store.Releases.Get(ctx, *env.CurrentReleaseID)
		if err != nil {
			return Target{}, err
		}
		if rel.Workload != "node-server" {
			return Target{}, fmt.Errorf("%w (production is a %s release)", ErrNoProduction, rel.Workload)
		}
		return Target{BaseURL: url(team.Namespace, env.ID), TeamID: p.TeamID, ProjectID: p.ID,
			EnvironmentID: env.ID, ReleaseID: rel.ID}, nil
	}
}

// RouteTimeoutSeconds is a release's route timeout: releases.
// route_timeout_seconds (migration 00080: ployd.toml [server]
// route_timeout, else the largest maxDuration the routes export), the
// same number the operator gives the HTTPRoute; else the default.
func RouteTimeoutSeconds(rel db.Release) int {
	if rel.RouteTimeoutSeconds != nil && *rel.RouteTimeoutSeconds >= 1 {
		return int(*rel.RouteTimeoutSeconds)
	}
	return DefaultRouteTimeoutSeconds
}
