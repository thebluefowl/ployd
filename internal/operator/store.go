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
	"github.com/thebluefowl/ployd/internal/extdb"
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
	Framework          *string `db:"framework"`
	// Database is "sqlite" (WP-21), else nil.
	Database             *string `db:"database"`
	DatabaseSeedPreviews bool    `db:"database_seed_previews"`
	// MaxReplicas is the team's ceiling for one environment's pods
	// (teams.quota.maxReplicas; nil means the install default).
	MaxReplicas *int32 `db:"max_replicas"`
}

const projectSelect = `SELECT p.id, p.team_id, t.slug AS team_slug, t.namespace, p.slug, p.name, p.repo_owner,
	p.repo_name, p.repo_installation_id, p.production_branch, p.root_directory, p.preview_mode, p.preview_branch,
	p.auto_deploy_paused, p.protect_previews, p.protect_production, p.runtime_memory_mib, p.framework, p.database, p.database_seed_previews,
	CASE WHEN jsonb_typeof(t.quota->'maxReplicas') = 'number' THEN (t.quota->>'maxReplicas')::int END AS max_replicas
	FROM projects p JOIN teams t ON t.id = p.team_id`

// EnvironmentRow is an environment, with its verified custom domains.
type EnvironmentRow struct {
	ID                string     `db:"id"`
	ProjectID         string     `db:"project_id"`
	Kind              string     `db:"kind"`
	RefBranch         *string    `db:"ref_branch"`
	RefPR             *int32     `db:"ref_pr"`
	Hostname          string     `db:"hostname"`
	State             string     `db:"state"`
	CurrentReleaseID  *string    `db:"current_release_id"`
	DeployedReleaseID *string    `db:"deployed_release_id"`
	Domains           []string   `db:"domains"`
	Asleep            bool       `db:"asleep"`
	WokenAt           *time.Time `db:"woken_at"`
	FailedReleaseID   *string    `db:"failed_release_id"`
	// FromFork: a preview of a pull request from a fork (migration
	// 00100); its pods never get the project's env.
	FromFork bool `db:"from_fork"`
	// SQLite restore request and last measured size (migration 00210).
	DBRestoreTo      *time.Time `db:"db_restore_to"`
	DBRestoreApplied bool       `db:"db_restore_applied"`
}

const envSelect = `SELECT e.id, e.project_id, e.kind, e.ref_branch, e.ref_pr, e.hostname, e.state,
	e.current_release_id, e.deployed_release_id, e.asleep, e.woken_at, e.failed_release_id, e.from_fork, e.db_restore_to, e.db_restore_applied,
	COALESCE((SELECT array_agg(d.hostname ORDER BY d.hostname) FROM domains d
	          WHERE d.environment_id = e.id AND d.verification_state = 'verified' AND d.tls_state = 'issued'), '{}') AS domains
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
	// ImageRef is the image by digest, <repo>@sha256:... (releases.image_ref,
	// migration 00050, written by ployd-build for node-server). Not taken
	// from builds.image_digest: that column holds the bare sha256:..., which
	// is not a pullable reference.
	ImageRef   *string `db:"image_ref"`
	Port       *int32  `db:"port"`
	HealthPath *string `db:"health_path"`
	// WP-15 (migration 00080).
	StaticManifestKey   *string `db:"static_manifest_key"`
	RouteTimeoutSeconds *int32  `db:"route_timeout_seconds"`
}

const releaseSelect = `SELECT r.id, r.environment_id, r.build_id, r.source, r.workload, r.resolved_config,
	r.env_snapshot_hash, r.pinned, r.pruned_at, b.commit_sha,
	r.image_ref, r.port, r.health_path, r.static_manifest_key, r.route_timeout_seconds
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

// ProductionEnvironmentID is the ID of a project's production environment.
func (s *Store) ProductionEnvironmentID(ctx context.Context, projectID string) (string, error) {
	e, err := get[EnvironmentRow](ctx, s.DB.Pool, envSelect+` WHERE e.project_id = $1 AND e.kind = 'production'`, projectID)
	return e.ID, err
}

// DBRestoreApplied records that the environment's database was restored to
// the requested time (the operator rendered the restore and the pod is up).
func (s *Store) DBRestoreApplied(ctx context.Context, envID string) error {
	_, err := s.DB.Pool.Exec(ctx, `UPDATE environments SET db_restore_applied = true, updated_at = now()
		WHERE id = $1 AND db_restore_to IS NOT NULL`, envID)
	return err
}

// SetDBSize records the measured size of the environment's SQLite file.
func (s *Store) SetDBSize(ctx context.Context, envID string, bytes int64) error {
	_, err := s.DB.Pool.Exec(ctx, `UPDATE environments SET db_size_bytes = $2
		WHERE id = $1 AND db_size_bytes IS DISTINCT FROM $2`, envID, bytes)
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

// Failure is what MarkFailed records about a rollout that cannot finish.
type Failure struct {
	TeamID        string
	ProjectID     string
	EnvironmentID string
	Release       ReleaseRow
	// Reason is one of deploy.failed's reasons; Message says why.
	Reason  string
	Message string
}

// MarkFailed marks the environment failed and writes deploy.failed, once
// per release (environments.failed_release_id guards it). The release that
// was serving keeps serving; the state says the last deploy failed.
func (s *Store) MarkFailed(ctx context.Context, f Failure) (bool, error) {
	wrote := false
	err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE environments SET failed_release_id = $2, state = 'failed', updated_at = now()
			WHERE id = $1 AND failed_release_id IS DISTINCT FROM $2 AND state <> 'deleted'`, f.EnvironmentID, f.Release.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		data := map[string]any{"releaseId": f.Release.ID, "reason": f.Reason}
		if f.Message != "" {
			data["message"] = f.Message
		}
		if f.Release.BuildID != nil {
			data["buildId"] = *f.Release.BuildID
		}
		if f.Release.CommitSHA != nil {
			data["commitSha"] = *f.Release.CommitSHA
		}
		if _, err := tx.Exec(ctx, `INSERT INTO events (id, type, team_id, project_id, environment_id, actor, data)
			VALUES ($1, 'deploy.failed', $2, $3, $4, $5, $6)`, db.NewID(db.PrefixEvent), f.TeamID, f.ProjectID,
			f.EnvironmentID, db.EventActor{Type: "system", Name: "ployd-operator"}, data); err != nil {
			return fmt.Errorf("insert deploy.failed: %w", err)
		}
		wrote = true
		return nil
	})
	return wrote, err
}

// MarkWoken records that a preview asked to wake (woken_at set by
// ployd-api) now serves: state running and, once, preview.woken with the
// wait.
func (s *Store) MarkWoken(ctx context.Context, teamID, projectID, envID string) (bool, error) {
	wrote := false
	err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		var since time.Time
		err := tx.QueryRow(ctx, `UPDATE environments e SET woken_at = NULL, state = 'running', updated_at = now()
			FROM (SELECT id, woken_at FROM environments WHERE id = $1 FOR UPDATE) old
			WHERE e.id = old.id AND old.woken_at IS NOT NULL AND e.state <> 'deleted'
			RETURNING old.woken_at`, envID).Scan(&since)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		waited := max(time.Since(since).Milliseconds(), 0)
		if _, err := tx.Exec(ctx, `INSERT INTO events (id, type, team_id, project_id, environment_id, actor, data)
			VALUES ($1, 'preview.woken', $2, $3, $4, $5, $6)`, db.NewID(db.PrefixEvent), teamID, projectID, envID,
			db.EventActor{Type: "system", Name: "ployd-operator"}, map[string]any{"waitedMs": waited}); err != nil {
			return fmt.Errorf("insert preview.woken: %w", err)
		}
		wrote = true
		return nil
	})
	return wrote, err
}

// RuntimeEnv returns the decrypted runtime values (kinds runtime and
// runtime_public; build values never reach pods) for an environment, with
// the external databases linked to the project in its scope (WP-23). It
// needs the Store's envelope (the install key).
func (s *Store) RuntimeEnv(ctx context.Context, prj ProjectRow, env EnvironmentRow) (map[string]string, error) {
	vars, err := s.DB.EnvVars.ListWithValues(ctx, prj.ID)
	if err != nil {
		return nil, err
	}
	links, err := s.DB.DBConnections.LinkedValues(ctx, prj.ID)
	if err != nil {
		return nil, err
	}
	return RuntimeEnvWithLinks(vars, links, env), nil
}

// RuntimeEnv picks the variables an environment's pods get: runtime and
// runtime_public kinds, scope production for production; for a preview
// scope preview, overridden by branch:<its branch>. A fork's preview gets
// none, approved or not (WP-12).
func RuntimeEnv(vars []db.EnvVar, env EnvironmentRow) map[string]string {
	return RuntimeEnvWithLinks(vars, nil, env)
}

// RuntimeEnvWithLinks is RuntimeEnv with linked external databases: each
// scope applies its links, then its env vars (a variable set by hand wins
// over a link of the same scope), and branch:<name> applies after
// preview, so a branch's own database wins over the previews' one. A
// fork's preview gets no database either.
func RuntimeEnvWithLinks(vars []db.EnvVar, links []db.LinkedDB, env EnvironmentRow) map[string]string {
	out, _ := pickEnv(vars, links, env)
	return out
}

// ExternalEnv is the runtime variables of an environment that reference
// External Secrets Operator stores (WP-28), picked by the same scope rules
// as RuntimeEnv; a variable set later in the scope order replaces one of the
// same key, whichever kind it is.
func ExternalEnv(vars []db.EnvVar, env EnvironmentRow) map[string]db.EnvVar {
	_, ext := pickEnv(vars, nil, env)
	return ext
}

// ExternalEnv reads the project's external variables for an environment.
func (s *Store) ExternalEnv(ctx context.Context, prj ProjectRow, env EnvironmentRow) (map[string]db.EnvVar, error) {
	vars, err := s.DB.EnvVars.ListByProject(ctx, prj.ID)
	if err != nil {
		return nil, err
	}
	return ExternalEnv(vars, env), nil
}

func pickEnv(vars []db.EnvVar, links []db.LinkedDB, env EnvironmentRow) (map[string]string, map[string]db.EnvVar) {
	out, ext := map[string]string{}, map[string]db.EnvVar{}
	if env.FromFork && env.Kind != "production" {
		return out, ext
	}
	pick := func(scope string) {
		for _, l := range links {
			if l.Scope == scope {
				for k, v := range extdb.Values(l.Engine, l.TLSMode, l.EnvVarName, l.URL, l.Token) {
					out[k] = v
					delete(ext, k)
				}
			}
		}
		for _, v := range vars {
			if v.Scope != scope || (v.Kind != "runtime" && v.Kind != "runtime_public") {
				continue
			}
			if v.Source == db.SourceExternal {
				delete(out, v.Key)
				ext[v.Key] = v
			} else {
				out[v.Key] = v.Value
				delete(ext, v.Key)
			}
		}
	}
	if env.Kind == "production" {
		pick("production")
		return out, ext
	}
	pick("preview")
	if env.RefBranch != nil && *env.RefBranch != "" {
		pick("branch:" + *env.RefBranch)
	}
	return out, ext
}

// SchemaReady reports whether the operator's migrations (00030, 00060,
// 00100, 00170) have run; only ployd-api migrates, so the operator waits
// for them.
func (s *Store) SchemaReady(ctx context.Context) (bool, error) {
	var ok bool
	err := s.DB.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'environments' AND column_name = 'from_fork')
		AND EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'db_connections' AND column_name = 'check_requested_at')`).Scan(&ok)
	return ok, err
}
