// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

// Project is an app built from one GitHub repo.
type Project struct {
	ID                 string  `db:"id"`
	TeamID             string  `db:"team_id"`
	Slug               string  `db:"slug"`
	Name               string  `db:"name"`
	RepoOwner          string  `db:"repo_owner"`
	RepoName           string  `db:"repo_name"`
	RepoInstallationID int64   `db:"repo_installation_id"`
	ProductionBranch   string  `db:"production_branch"`
	RootDirectory      string  `db:"root_directory"`
	Framework          *string `db:"framework"`
	Workload           *string `db:"workload"`
	NodeVersion        *string `db:"node_version"`
	PreviewMode        string  `db:"preview_mode"`
	PreviewBranch      *string `db:"preview_branch"`
	AutoDeployPaused   bool    `db:"auto_deploy_paused"`
	RuntimePublicEnv   bool    `db:"runtime_public_env"`
	ProtectPreviews    bool    `db:"protect_previews"`
	ProtectProduction  bool    `db:"protect_production"`
	RuntimeMemoryMiB   int     `db:"runtime_memory_mib"`
	BuildMemoryMiB     int     `db:"build_memory_mib"`
	// Database is "sqlite" for an app with a SQLite database (WP-21), else nil.
	Database             *string `db:"database"`
	DatabaseSeedPreviews bool    `db:"database_seed_previews"`
	// GithubWriteAccess lets Ployd open pull requests in the repository (WP-26).
	GithubWriteAccess bool      `db:"github_write_access"`
	CreatedAt         time.Time `db:"created_at"`
	UpdatedAt         time.Time `db:"updated_at"`
}

// NewProject returns a Project with the contract defaults (previews per PR,
// previews protected, 512 MiB runtime, 4096 MiB build, root ".").
func NewProject(teamID, slug, name, repoOwner, repoName string, installationID int64, productionBranch string) Project {
	return Project{TeamID: teamID, Slug: slug, Name: name, RepoOwner: repoOwner, RepoName: repoName,
		RepoInstallationID: installationID, ProductionBranch: productionBranch, RootDirectory: ".",
		PreviewMode: "pr", ProtectPreviews: true, RuntimeMemoryMiB: 512, BuildMemoryMiB: 4096}
}

var projectWritable = []string{"team_id", "slug", "name", "repo_owner", "repo_name", "repo_installation_id",
	"production_branch", "root_directory", "framework", "workload", "node_version", "preview_mode", "preview_branch",
	"auto_deploy_paused", "runtime_public_env", "protect_previews", "protect_production", "runtime_memory_mib", "build_memory_mib",
	"database", "database_seed_previews", "github_write_access"}

func projectArgs(p Project) []any {
	return []any{p.TeamID, p.Slug, p.Name, p.RepoOwner, p.RepoName, p.RepoInstallationID, p.ProductionBranch,
		p.RootDirectory, p.Framework, p.Workload, p.NodeVersion, p.PreviewMode, p.PreviewBranch, p.AutoDeployPaused,
		p.RuntimePublicEnv, p.ProtectPreviews, p.ProtectProduction, p.RuntimeMemoryMiB, p.BuildMemoryMiB,
		p.Database, p.DatabaseSeedPreviews, p.GithubWriteAccess}
}

// ProjectRepo stores projects.
type ProjectRepo struct{ base }

// Create inserts p (start from NewProject for the defaults); an empty ID
// gets a new one.
func (r *ProjectRepo) Create(ctx context.Context, p Project) (Project, error) {
	return one[Project](ctx, r.db, insertSQL("projects", append([]string{"id"}, projectWritable...), colsOf[Project]()),
		append([]any{idOr(p.ID, PrefixProject)}, projectArgs(p)...)...)
}

// Get returns the project with id.
func (r *ProjectRepo) Get(ctx context.Context, id string) (Project, error) {
	return one[Project](ctx, r.db, `SELECT `+colsOf[Project]()+` FROM projects WHERE id = $1`, id)
}

// GetBySlug returns the project with slug.
func (r *ProjectRepo) GetBySlug(ctx context.Context, slug string) (Project, error) {
	return one[Project](ctx, r.db, `SELECT `+colsOf[Project]()+` FROM projects WHERE slug = $1`, slug)
}

// ListByTeam returns a page of a team's projects, newest first.
func (r *ProjectRepo) ListByTeam(ctx context.Context, teamID string, p Page) ([]Project, string, error) {
	l := p.limit()
	items, err := many[Project](ctx, r.db, `SELECT `+colsOf[Project]()+` FROM projects
		WHERE team_id = $1 AND ($2 = '' OR id < $2) ORDER BY id DESC LIMIT $3`, teamID, p.After, l)
	return items, next(items, l, func(v Project) string { return v.ID }), err
}

// ByTeamRepo returns the team's project built from owner/name (ErrNotFound
// when it has none).
func (r *ProjectRepo) ByTeamRepo(ctx context.Context, teamID, owner, name string) (Project, error) {
	return one[Project](ctx, r.db, `SELECT `+colsOf[Project]()+` FROM projects
		WHERE team_id = $1 AND lower(repo_owner) = lower($2) AND lower(repo_name) = lower($3) ORDER BY id LIMIT 1`,
		teamID, owner, name)
}

// ListByRepo lists the projects built from a repo (webhook routing).
func (r *ProjectRepo) ListByRepo(ctx context.Context, installationID int64, owner, name string) ([]Project, error) {
	return many[Project](ctx, r.db, `SELECT `+colsOf[Project]()+` FROM projects
		WHERE repo_installation_id = $1 AND lower(repo_owner) = lower($2) AND lower(repo_name) = lower($3) ORDER BY id`,
		installationID, owner, name)
}

// Update writes every field of p except ID and CreatedAt.
func (r *ProjectRepo) Update(ctx context.Context, p Project) (Project, error) {
	set := ""
	for i, c := range projectWritable {
		if i > 0 {
			set += ", "
		}
		set += c + " = $" + itoa(i+2)
	}
	return one[Project](ctx, r.db, `UPDATE projects SET `+set+`, updated_at = now() WHERE id = $1 RETURNING `+colsOf[Project](),
		append([]any{p.ID}, projectArgs(p)...)...)
}

// SetAutoDeployPaused pauses or resumes auto-deploy (UC1: a production
// rollback pauses it).
func (r *ProjectRepo) SetAutoDeployPaused(ctx context.Context, id string, paused bool) error {
	return execOne(ctx, r.db, `UPDATE projects SET auto_deploy_paused = $2, updated_at = now() WHERE id = $1`, id, paused)
}

// Delete removes a project and everything under it.
func (r *ProjectRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM projects WHERE id = $1`, id)
}

// Environment is production or one preview of a project.
type Environment struct {
	ID               string     `db:"id"`
	ProjectID        string     `db:"project_id"`
	Kind             string     `db:"kind"`
	RefBranch        *string    `db:"ref_branch"`
	RefPR            *int       `db:"ref_pr"`
	Hostname         string     `db:"hostname"`
	State            string     `db:"state"`
	CurrentReleaseID *string    `db:"current_release_id"`
	LastRequestAt    *time.Time `db:"last_request_at"`
	CreatedAt        time.Time  `db:"created_at"`
	UpdatedAt        time.Time  `db:"updated_at"`
	// Previews (migrations 00060 and 00100, WP-12).
	Asleep             bool       `db:"asleep"`
	FromFork           bool       `db:"from_fork"`
	LastPushAt         *time.Time `db:"last_push_at"`
	QueuedAt           *time.Time `db:"queued_at"`
	OpenConnections    int        `db:"open_connections"`
	HeadSHA            *string    `db:"head_sha"`
	GithubDeploymentID *int64     `db:"github_deployment_id"`
	GithubCommentID    *int64     `db:"github_comment_id"`
	// SQLite database (migration 00210, WP-21).
	DBRestoreTo      *time.Time `db:"db_restore_to"`
	DBRestoreApplied bool       `db:"db_restore_applied"`
	DBSizeBytes      *int64     `db:"db_size_bytes"`
}

// EnvironmentRepo stores environments.
type EnvironmentRepo struct{ base }

// Create inserts e; an empty ID gets a new one, an empty State is
// "building". A second production environment for a project is ErrConflict.
func (r *EnvironmentRepo) Create(ctx context.Context, e Environment) (Environment, error) {
	if e.State == "" {
		e.State = "building"
	}
	return one[Environment](ctx, r.db, insertSQL("environments",
		[]string{"id", "project_id", "kind", "ref_branch", "ref_pr", "hostname", "state", "from_fork", "last_push_at",
			"head_sha"}, colsOf[Environment]()),
		idOr(e.ID, PrefixEnvironment), e.ProjectID, e.Kind, e.RefBranch, e.RefPR, e.Hostname, e.State, e.FromFork,
		e.LastPushAt, e.HeadSHA)
}

// Get returns the environment with id.
func (r *EnvironmentRepo) Get(ctx context.Context, id string) (Environment, error) {
	return one[Environment](ctx, r.db, `SELECT `+colsOf[Environment]()+` FROM environments WHERE id = $1`, id)
}

// GetByHostname returns the environment serving hostname.
func (r *EnvironmentRepo) GetByHostname(ctx context.Context, hostname string) (Environment, error) {
	return one[Environment](ctx, r.db, `SELECT `+colsOf[Environment]()+` FROM environments WHERE hostname = $1`, hostname)
}

// GetProduction returns a project's production environment.
func (r *EnvironmentRepo) GetProduction(ctx context.Context, projectID string) (Environment, error) {
	return one[Environment](ctx, r.db, `SELECT `+colsOf[Environment]()+` FROM environments
		WHERE project_id = $1 AND kind = 'production'`, projectID)
}

// ListByProject lists a project's environments, production first.
func (r *EnvironmentRepo) ListByProject(ctx context.Context, projectID string) ([]Environment, error) {
	return many[Environment](ctx, r.db, `SELECT `+colsOf[Environment]()+` FROM environments
		WHERE project_id = $1 ORDER BY kind = 'preview', id DESC`, projectID)
}

// SetState changes the environment's state.
func (r *EnvironmentRepo) SetState(ctx context.Context, id, state string) error {
	return execOne(ctx, r.db, `UPDATE environments SET state = $2, updated_at = now() WHERE id = $1`, id, state)
}

// SetCurrentRelease points the environment at releaseID.
func (r *EnvironmentRepo) SetCurrentRelease(ctx context.Context, id, releaseID string) error {
	return execOne(ctx, r.db, `UPDATE environments SET current_release_id = $2, updated_at = now() WHERE id = $1`, id, releaseID)
}

// RequestDBRestore asks for the environment's SQLite database to be restored
// to at; the operator does it and sets db_restore_applied.
func (r *EnvironmentRepo) RequestDBRestore(ctx context.Context, id string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE environments SET db_restore_to = $2, db_restore_applied = false, updated_at = now()
		WHERE id = $1`, id, at)
}

// TouchRequest records the latest request time (idle sleep).
func (r *EnvironmentRepo) TouchRequest(ctx context.Context, id string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE environments SET last_request_at = greatest(last_request_at, $2) WHERE id = $1`, id, at)
}

// Delete removes an environment and its releases.
func (r *EnvironmentRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM environments WHERE id = $1`, id)
}

// Build is one build of a commit.
type Build struct {
	ID              string     `db:"id"`
	ProjectID       string     `db:"project_id"`
	CommitSHA       string     `db:"commit_sha"`
	CommitMessage   *string    `db:"commit_message"`
	Branch          string     `db:"branch"`
	PRNumber        *int       `db:"pr_number"`
	FromFork        bool       `db:"from_fork"`
	Status          string     `db:"status"`
	Trigger         string     `db:"trigger"`
	TriggeredBy     *string    `db:"triggered_by"`
	BuildKey        *string    `db:"build_key"`
	ReusedReleaseID *string    `db:"reused_release_id"`
	FailureReason   *string    `db:"failure_reason"`
	ImageDigest     *string    `db:"image_digest"`
	CreatedAt       time.Time  `db:"created_at"`
	StartedAt       *time.Time `db:"started_at"`
	FinishedAt      *time.Time `db:"finished_at"`
	// QueueReason says why a queued build waits for a team limit (WP-22).
	QueueReason *string `db:"queue_reason"`
}

// BuildRepo stores builds.
type BuildRepo struct{ base }

// Create inserts b; an empty ID gets a new one, an empty Status is "queued".
func (r *BuildRepo) Create(ctx context.Context, b Build) (Build, error) {
	if b.Status == "" {
		b.Status = "queued"
	}
	return one[Build](ctx, r.db, insertSQL("builds", []string{"id", "project_id", "commit_sha", "commit_message", "branch",
		"pr_number", "from_fork", "status", "trigger", "triggered_by", "build_key"}, colsOf[Build]()),
		idOr(b.ID, PrefixBuild), b.ProjectID, b.CommitSHA, b.CommitMessage, b.Branch, b.PRNumber, b.FromFork,
		b.Status, b.Trigger, b.TriggeredBy, b.BuildKey)
}

// Get returns the build with id.
func (r *BuildRepo) Get(ctx context.Context, id string) (Build, error) {
	return one[Build](ctx, r.db, `SELECT `+colsOf[Build]()+` FROM builds WHERE id = $1`, id)
}

// ListByProject returns a page of a project's builds, newest first.
func (r *BuildRepo) ListByProject(ctx context.Context, projectID string, p Page) ([]Build, string, error) {
	l := p.limit()
	items, err := many[Build](ctx, r.db, `SELECT `+colsOf[Build]()+` FROM builds
		WHERE project_id = $1 AND ($2 = '' OR id < $2) ORDER BY id DESC LIMIT $3`, projectID, p.After, l)
	return items, next(items, l, func(v Build) string { return v.ID }), err
}

// Start marks a build running.
func (r *BuildRepo) Start(ctx context.Context, id string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE builds SET status = 'running', started_at = $2 WHERE id = $1`, id, at)
}

// BuildResult is how a build ended.
type BuildResult struct {
	Status          string
	FinishedAt      time.Time
	ImageDigest     *string
	FailureReason   *string
	ReusedReleaseID *string
}

// Finish records how a build ended.
func (r *BuildRepo) Finish(ctx context.Context, id string, res BuildResult) (Build, error) {
	return one[Build](ctx, r.db, `UPDATE builds SET status = $2, finished_at = $3, image_digest = $4,
		failure_reason = $5, reused_release_id = $6 WHERE id = $1 RETURNING `+colsOf[Build](),
		id, res.Status, res.FinishedAt, res.ImageDigest, res.FailureReason, res.ReusedReleaseID)
}

// SetStatus changes a build's status (approve, cancel).
func (r *BuildRepo) SetStatus(ctx context.Context, id, status string) error {
	return execOne(ctx, r.db, `UPDATE builds SET status = $2 WHERE id = $1`, id, status)
}

// Release is a deploy of a build (or of a rollback or promote) into an
// environment.
type Release struct {
	ID              string         `db:"id"`
	EnvironmentID   string         `db:"environment_id"`
	BuildID         *string        `db:"build_id"`
	Source          string         `db:"source"`
	RolledBackFrom  *string        `db:"rolled_back_from"`
	Workload        string         `db:"workload"`
	ResolvedConfig  map[string]any `db:"resolved_config"`
	EnvSnapshotHash *string        `db:"env_snapshot_hash"`
	CreatedBy       *string        `db:"created_by"`
	Pinned          bool           `db:"pinned"`
	CreatedAt       time.Time      `db:"created_at"`
	// node-server releases (migration 00050): the image by digest, the
	// port and the readiness path (nil: a TCP check).
	ImageRef   *string `db:"image_ref"`
	Port       int     `db:"port"`
	HealthPath *string `db:"health_path"`
	// WP-15 (migration 00080): the manifest of the files ployd-edge serves
	// for a node-server release (Next.js static assets), the gateway's
	// route timeout and the build plan's framework.
	StaticManifestKey   *string `db:"static_manifest_key"`
	RouteTimeoutSeconds *int32  `db:"route_timeout_seconds"`
	Framework           *string `db:"framework"`
}

// DefaultReleasePort is a release's port when none is given.
const DefaultReleasePort = 3000

// ReleaseRepo stores releases.
type ReleaseRepo struct{ base }

// Create inserts rel; an empty ID gets a new one.
func (r *ReleaseRepo) Create(ctx context.Context, rel Release) (Release, error) {
	if rel.ResolvedConfig == nil {
		rel.ResolvedConfig = map[string]any{}
	}
	if rel.Port == 0 {
		rel.Port = DefaultReleasePort
	}
	return one[Release](ctx, r.db, insertSQL("releases", []string{"id", "environment_id", "build_id", "source",
		"rolled_back_from", "workload", "resolved_config", "env_snapshot_hash", "created_by", "pinned",
		"image_ref", "port", "health_path", "static_manifest_key", "route_timeout_seconds", "framework"}, colsOf[Release]()),
		idOr(rel.ID, PrefixRelease), rel.EnvironmentID, rel.BuildID, rel.Source, rel.RolledBackFrom, rel.Workload,
		rel.ResolvedConfig, rel.EnvSnapshotHash, rel.CreatedBy, rel.Pinned, rel.ImageRef, rel.Port, rel.HealthPath,
		rel.StaticManifestKey, rel.RouteTimeoutSeconds, rel.Framework)
}

// Get returns the release with id.
func (r *ReleaseRepo) Get(ctx context.Context, id string) (Release, error) {
	return one[Release](ctx, r.db, `SELECT `+colsOf[Release]()+` FROM releases WHERE id = $1`, id)
}

// ListByEnvironment returns a page of an environment's releases, newest
// first.
func (r *ReleaseRepo) ListByEnvironment(ctx context.Context, environmentID string, p Page) ([]Release, string, error) {
	l := p.limit()
	items, err := many[Release](ctx, r.db, `SELECT `+colsOf[Release]()+` FROM releases
		WHERE environment_id = $1 AND ($2 = '' OR id < $2) ORDER BY id DESC LIMIT $3`, environmentID, p.After, l)
	return items, next(items, l, func(v Release) string { return v.ID }), err
}

// SetPinned pins or unpins a release (kept by garbage collection).
func (r *ReleaseRepo) SetPinned(ctx context.Context, id string, pinned bool) error {
	return execOne(ctx, r.db, `UPDATE releases SET pinned = $2 WHERE id = $1`, id, pinned)
}

// Domain is a custom hostname on an environment.
type Domain struct {
	ID                string     `db:"id"`
	ProjectID         string     `db:"project_id"`
	EnvironmentID     string     `db:"environment_id"`
	Hostname          string     `db:"hostname"`
	VerificationState string     `db:"verification_state"`
	TLSState          string     `db:"tls_state"`
	OwnershipValue    string     `db:"ownership_value"`
	Message           *string    `db:"message"`
	LastCheckedAt     *time.Time `db:"last_checked_at"`
	CreatedAt         time.Time  `db:"created_at"`
}

// DomainRepo stores domains.
type DomainRepo struct{ base }

// Create inserts d; an empty ID gets a new one; empty states start pending.
func (r *DomainRepo) Create(ctx context.Context, d Domain) (Domain, error) {
	if d.VerificationState == "" {
		d.VerificationState = "pending_dns"
	}
	if d.TLSState == "" {
		d.TLSState = "pending"
	}
	return one[Domain](ctx, r.db, insertSQL("domains", []string{"id", "project_id", "environment_id", "hostname",
		"verification_state", "tls_state", "ownership_value"}, colsOf[Domain]()),
		idOr(d.ID, PrefixDomain), d.ProjectID, d.EnvironmentID, d.Hostname, d.VerificationState, d.TLSState, d.OwnershipValue)
}

// Get returns the domain with id.
func (r *DomainRepo) Get(ctx context.Context, id string) (Domain, error) {
	return one[Domain](ctx, r.db, `SELECT `+colsOf[Domain]()+` FROM domains WHERE id = $1`, id)
}

// GetByHostname returns the domain for hostname.
func (r *DomainRepo) GetByHostname(ctx context.Context, hostname string) (Domain, error) {
	return one[Domain](ctx, r.db, `SELECT `+colsOf[Domain]()+` FROM domains WHERE hostname = $1`, hostname)
}

// ListByProject lists a project's domains by hostname.
func (r *DomainRepo) ListByProject(ctx context.Context, projectID string) ([]Domain, error) {
	return many[Domain](ctx, r.db, `SELECT `+colsOf[Domain]()+` FROM domains WHERE project_id = $1 ORDER BY hostname`, projectID)
}

// SetState records a verification check.
func (r *DomainRepo) SetState(ctx context.Context, id, verification, tls string, message *string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE domains SET verification_state = $2, tls_state = $3, message = $4,
		last_checked_at = $5 WHERE id = $1`, id, verification, tls, message, at)
}

// Delete removes a domain.
func (r *DomainRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM domains WHERE id = $1`, id)
}

// DeployHook is a URL that triggers a build of Branch. Hash is a hash of
// its secret.
type DeployHook struct {
	ID        string    `db:"id"`
	ProjectID string    `db:"project_id"`
	Name      string    `db:"name"`
	Branch    string    `db:"branch"`
	Hash      []byte    `db:"hash"`
	CreatedBy *string   `db:"created_by"`
	CreatedAt time.Time `db:"created_at"`
}

// DeployHookRepo stores deploy hooks.
type DeployHookRepo struct{ base }

// Create inserts h; an empty ID gets a new one.
func (r *DeployHookRepo) Create(ctx context.Context, h DeployHook) (DeployHook, error) {
	return one[DeployHook](ctx, r.db, insertSQL("deploy_hooks", []string{"id", "project_id", "name", "branch", "hash", "created_by"},
		colsOf[DeployHook]()), idOr(h.ID, PrefixDeployHook), h.ProjectID, h.Name, h.Branch, h.Hash, h.CreatedBy)
}

// GetByHash finds the hook whose secret hashes to hash.
func (r *DeployHookRepo) GetByHash(ctx context.Context, hash []byte) (DeployHook, error) {
	return one[DeployHook](ctx, r.db, `SELECT `+colsOf[DeployHook]()+` FROM deploy_hooks WHERE hash = $1`, hash)
}

// ListByProject lists a project's hooks.
func (r *DeployHookRepo) ListByProject(ctx context.Context, projectID string) ([]DeployHook, error) {
	return many[DeployHook](ctx, r.db, `SELECT `+colsOf[DeployHook]()+` FROM deploy_hooks WHERE project_id = $1 ORDER BY id`, projectID)
}

// Delete removes a hook.
func (r *DeployHookRepo) Delete(ctx context.Context, id string) error {
	return execOne(ctx, r.db, `DELETE FROM deploy_hooks WHERE id = $1`, id)
}

// ShareLink lets someone without a session open a protected preview until
// ExpiresAt, unless revoked.
type ShareLink struct {
	ID            string     `db:"id"`
	EnvironmentID string     `db:"environment_id"`
	CreatedBy     *string    `db:"created_by"`
	ExpiresAt     time.Time  `db:"expires_at"`
	RevokedAt     *time.Time `db:"revoked_at"`
	CreatedAt     time.Time  `db:"created_at"`
}

// ShareLinkRepo stores share links.
type ShareLinkRepo struct{ base }

// Create inserts s; an empty ID gets a new one.
func (r *ShareLinkRepo) Create(ctx context.Context, s ShareLink) (ShareLink, error) {
	return one[ShareLink](ctx, r.db, insertSQL("share_links", []string{"id", "environment_id", "created_by", "expires_at"},
		colsOf[ShareLink]()), idOr(s.ID, PrefixShareLink), s.EnvironmentID, s.CreatedBy, s.ExpiresAt)
}

// Get returns the share link with id.
func (r *ShareLinkRepo) Get(ctx context.Context, id string) (ShareLink, error) {
	return one[ShareLink](ctx, r.db, `SELECT `+colsOf[ShareLink]()+` FROM share_links WHERE id = $1`, id)
}

// Revoke ends a share link now.
func (r *ShareLinkRepo) Revoke(ctx context.Context, id string, at time.Time) error {
	return execOne(ctx, r.db, `UPDATE share_links SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL`, id, at)
}
