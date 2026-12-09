// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
)

// Store is the operator's view of Postgres: the rows it projects into CRs,
// the status it mirrors back and the events it writes. Its queries live here
// (not in internal/db) because only the operator needs these joins.
type Store struct {
	DB *db.Store
}

// ErrNotFound means the row is gone (the CR must go too).
var ErrNotFound = db.ErrNotFound

// ProjectRow is a project with its team.
type ProjectRow struct {
	ID                 string  `db:"id"`
	TeamID             string  `db:"team_id"`
	TeamSlug           string  `db:"team_slug"`
	Namespace          string  `db:"namespace"`
	Slug               string  `db:"slug"`
	Name               string  `db:"name"`
	RepoOwner          string  `db:"repo_owner"`
	RepoName           string  `db:"repo_name"`
	RepoInstallationID int64   `db:"repo_installation_id"`
	ProductionBranch   string  `db:"production_branch"`
	RootDirectory      string  `db:"root_directory"`
	PreviewMode        string  `db:"preview_mode"`
	PreviewBranch      *string `db:"preview_branch"`
	AutoDeployPaused   bool    `db:"auto_deploy_paused"`
	ProtectPreviews    bool    `db:"protect_previews"`
	ProtectProduction  bool    `db:"protect_production"`
	RuntimeMemoryMiB   int32   `db:"runtime_memory_mib"`
}

const projectSelect = `SELECT p.id, p.team_id, t.slug AS team_slug, t.namespace, p.slug, p.name, p.repo_owner,
	p.repo_name, p.repo_installation_id, p.production_branch, p.root_directory, p.preview_mode, p.preview_branch,
	p.auto_deploy_paused, p.protect_previews, p.protect_production, p.runtime_memory_mib
	FROM projects p JOIN teams t ON t.id = p.team_id`

// EnvironmentRow is an environment, with its verified custom domains.
type EnvironmentRow struct {
	ID                string   `db:"id"`
	ProjectID         string   `db:"project_id"`
	Kind              string   `db:"kind"`
	RefBranch         *string  `db:"ref_branch"`
	RefPR             *int32   `db:"ref_pr"`
	Hostname          string   `db:"hostname"`
	State             string   `db:"state"`
	CurrentReleaseID  *string  `db:"current_release_id"`
	DeployedReleaseID *string  `db:"deployed_release_id"`
	Domains           []string `db:"domains"`
}

const envSelect = `SELECT e.id, e.project_id, e.kind, e.ref_branch, e.ref_pr, e.hostname, e.state,
	e.current_release_id, e.deployed_release_id,
	COALESCE((SELECT array_agg(d.hostname ORDER BY d.hostname) FROM domains d
	          WHERE d.environment_id = e.id AND d.verification_state = 'verified'), '{}') AS domains
	FROM environments e`

// ReleaseRow is a release with what its build recorded.
type ReleaseRow struct {
	ID              string         `db:"id"`
	EnvironmentID   string         `db:"environment_id"`
	BuildID         *string        `db:"build_id"`
	Source          string         `db:"source"`
	Workload        string         `db:"workload"`
	ResolvedConfig  map[string]any `db:"resolved_config"`
	EnvSnapshotHash *string        `db:"env_snapshot_hash"`
	Pinned          bool           `db:"pinned"`
	PrunedAt        *time.Time     `db:"pruned_at"`
	CommitSHA       *string        `db:"commit_sha"`
	// ImageDigest is the release's image by digest: releases.image_ref
	// (migration 00050, <repo>@sha256:...), else the build's digest.
	ImageDigest *string `db:"image_digest"`
}

const releaseSelect = `SELECT r.id, r.environment_id, r.build_id, r.source, r.workload, r.resolved_config,
	r.env_snapshot_hash, r.pinned, r.pruned_at, b.commit_sha,
	COALESCE(r.image_ref, b.image_digest) AS image_digest
	FROM releases r LEFT JOIN builds b ON b.id = r.build_id`

func get[T any](ctx context.Context, q db.DBTX, sql string, args ...any) (T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		var zero T
		return zero, err
	}
	v, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[T])
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

func ids(ctx context.Context, q db.DBTX, sql string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Project returns the project with id.
func (s *Store) Project(ctx context.Context, id string) (ProjectRow, error) {
	return get[ProjectRow](ctx, s.DB.Pool, projectSelect+` WHERE p.id = $1`, id)
}

// ProjectBySlug returns the project with slug (the Project CR's name).
func (s *Store) ProjectBySlug(ctx context.Context, slug string) (ProjectRow, error) {
	return get[ProjectRow](ctx, s.DB.Pool, projectSelect+` WHERE p.slug = $1`, slug)
}

// Environment returns the environment with id.
func (s *Store) Environment(ctx context.Context, id string) (EnvironmentRow, error) {
	return get[EnvironmentRow](ctx, s.DB.Pool, envSelect+` WHERE e.id = $1`, id)
}

// Release returns the release with id.
func (s *Store) Release(ctx context.Context, id string) (ReleaseRow, error) {
	return get[ReleaseRow](ctx, s.DB.Pool, releaseSelect+` WHERE r.id = $1`, id)
}

// AllIDs lists every project, live environment and unpruned release, for a
// full resync.
func (s *Store) AllIDs(ctx context.Context) (projects, envs, releases []string, err error) {
	if projects, err = ids(ctx, s.DB.Pool, `SELECT id FROM projects ORDER BY id`); err != nil {
		return
	}
	if envs, err = ids(ctx, s.DB.Pool, `SELECT id FROM environments WHERE state <> 'deleted' ORDER BY id`); err != nil {
		return
	}
	releases, err = ids(ctx, s.DB.Pool, `SELECT id FROM releases WHERE pruned_at IS NULL ORDER BY id`)
	return
}

// Deploy is what MarkDeployed records about a pointer swap.
type Deploy struct {
	TeamID        string
	ProjectID     string
	EnvironmentID string
	Release       ReleaseRow
	URL           string
}

// MarkDeployed mirrors "environment serves release" to Postgres and, when
// that is new, writes the deploy.succeeded event in the same transaction.
// It reports whether the event was written; calling it again for the same
// release writes nothing, so a retried reconcile never duplicates the event.
func (s *Store) MarkDeployed(ctx context.Context, d Deploy) (bool, error) {
	wrote := false
	err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE environments
			SET deployed_release_id = $2, deployed_at = now(), state = 'running', updated_at = now()
			WHERE id = $1 AND deployed_release_id IS DISTINCT FROM $2`, d.EnvironmentID, d.Release.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		data := map[string]any{"releaseId": d.Release.ID, "url": d.URL, "source": d.Release.Source}
		if d.Release.BuildID != nil {
			data["buildId"] = *d.Release.BuildID
		}
		if d.Release.CommitSHA != nil {
			data["commitSha"] = *d.Release.CommitSHA
		}
		if _, err := tx.Exec(ctx, `INSERT INTO events (id, type, team_id, project_id, environment_id, actor, data)
			VALUES ($1, 'deploy.succeeded', $2, $3, $4, $5, $6)`, db.NewID(db.PrefixEvent), d.TeamID, d.ProjectID,
			d.EnvironmentID, db.EventActor{Type: "system", Name: "ployd-operator"}, data); err != nil {
			return fmt.Errorf("insert deploy.succeeded: %w", err)
		}
		wrote = true
		return nil
	})
	return wrote, err
}

// SetState mirrors an Environment's phase to its row (only when it
// changed, and never over "deleted").
func (s *Store) SetState(ctx context.Context, envID, state string) error {
	_, err := s.DB.Pool.Exec(ctx, `UPDATE environments SET state = $2, updated_at = now()
		WHERE id = $1 AND state <> $2 AND state <> 'deleted'`, envID, state)
	return err
}

// KeepReleases is how many releases per environment garbage collection
// keeps, besides pinned ones and the one serving.
const KeepReleases = 20

// PruneReleases marks every release of envID beyond the newest keep as
// pruned, except pinned ones and those the environment points at, and
// returns their IDs. Rows stay for history (only CRs are removed).
func (s *Store) PruneReleases(ctx context.Context, envID string, keep int) ([]string, error) {
	return ids(ctx, s.DB.Pool, `UPDATE releases SET pruned_at = now() WHERE id IN (
		SELECT r.id FROM (
			SELECT id, pinned, row_number() OVER (ORDER BY id DESC) AS n
			FROM releases WHERE environment_id = $1 AND pruned_at IS NULL
		) r, environments e
		WHERE e.id = $1 AND r.n > $2 AND NOT r.pinned
		  AND r.id IS DISTINCT FROM e.current_release_id
		  AND r.id IS DISTINCT FROM e.deployed_release_id
	) RETURNING id`, envID, keep)
}

// SchemaReady reports whether the operator's migration (00030) has run;
// only ployd-api migrates, so the operator waits for it.
func (s *Store) SchemaReady(ctx context.Context) (bool, error) {
	var ok bool
	err := s.DB.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'releases' AND column_name = 'pruned_at')`).Scan(&ok)
	return ok, err
}
