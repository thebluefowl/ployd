// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db

import (
	"context"
	"time"
)

// BuildJob is a builds row with the columns the build scheduler keeps
// (migration 00040). Build stays the API's view of the same row.
type BuildJob struct {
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
	CreatedAt       time.Time  `db:"created_at"`
	StartedAt       *time.Time `db:"started_at"`
	FinishedAt      *time.Time `db:"finished_at"`
	QueueReason     *string    `db:"queue_reason"`
	ReleaseID       *string    `db:"release_id"`
	EnvironmentID   *string    `db:"environment_id"`
	Approval        string     `db:"approval"`
	ApprovedBy      *string    `db:"approved_by"`
	ApprovedAt      *time.Time `db:"approved_at"`
	ClaimedBy       *string    `db:"claimed_by"`
	HeartbeatAt     *time.Time `db:"heartbeat_at"`
	Attempts        int        `db:"attempts"`
	PodName         *string    `db:"pod_name"`
	NodeName        *string    `db:"node_name"`
	ManifestKey     *string    `db:"manifest_key"`
	// PromotedFrom is the preview release a promote rebuild comes from
	// (migration 00100).
	PromotedFrom *string `db:"promoted_from"`
}

// Build priorities: production pushes first, then pull request previews,
// then other branches.
const buildPrioritySQL = `CASE WHEN b.pr_number IS NULL AND b.branch = p.production_branch THEN 0
	WHEN b.pr_number IS NOT NULL THEN 1 ELSE 2 END`

// GetJob returns the scheduler's view of build id.
func (r *BuildRepo) GetJob(ctx context.Context, id string) (BuildJob, error) {
	return one[BuildJob](ctx, r.db, `SELECT `+colsOf[BuildJob]()+` FROM builds WHERE id = $1`, id)
}

// CancelSuperseded cancels every unfinished build (queued, running or
// awaiting approval) that has a newer build of the same project, branch and
// pull request, and returns them. failure_reason is "superseded"; the
// scheduler deletes their pods and emits build.failed.
func (r *BuildRepo) CancelSuperseded(ctx context.Context) ([]BuildJob, error) {
	return many[BuildJob](ctx, r.db, `UPDATE builds b SET status = 'cancelled', failure_reason = 'superseded',
		finished_at = now()
		WHERE b.status IN ('queued', 'running', 'awaiting_approval') AND EXISTS (
			SELECT 1 FROM builds n WHERE n.project_id = b.project_id AND n.branch = b.branch
				AND n.pr_number IS NOT DISTINCT FROM b.pr_number AND n.from_fork = b.from_fork
				AND (n.created_at, n.id) > (b.created_at, b.id)
				AND n.status IN ('awaiting_approval', 'queued', 'running', 'succeeded'))
		RETURNING `+prefixed("b", colsOf[BuildJob]()))
}

// ClaimNext takes the next runnable queued build (FOR UPDATE SKIP LOCKED,
// so replicas never take the same one), production first, then pull
// requests, then branches, oldest first within a priority. It marks the
// build running for owner and gives it releaseID unless it already has one.
// A fork build is runnable only once approved; a build of a team in
// blockedTeams (at a build limit, WP-22) is skipped. ErrNotFound when the
// queue is empty.
func (r *BuildRepo) ClaimNext(ctx context.Context, owner, releaseID string, blockedTeams []string) (BuildJob, error) {
	return one[BuildJob](ctx, r.db, `WITH next AS (
		SELECT b.id FROM builds b JOIN projects p ON p.id = b.project_id
		WHERE b.status = 'queued' AND (NOT b.from_fork OR b.approval = 'approved') AND p.team_id <> ALL($3)
		ORDER BY `+buildPrioritySQL+`, b.created_at, b.id
		LIMIT 1 FOR UPDATE OF b SKIP LOCKED)
	UPDATE builds b SET status = 'running', started_at = now(), claimed_by = $1, heartbeat_at = now(),
		release_id = coalesce(b.release_id, $2), queue_reason = NULL
	FROM next WHERE b.id = next.id
	RETURNING `+prefixed("b", colsOf[BuildJob]()), owner, releaseID, nonNilStrings(blockedTeams))
}

// Heartbeat records that owner still runs builds ids.
func (r *BuildRepo) Heartbeat(ctx context.Context, owner string, ids []string) error {
	_, err := r.db.Exec(ctx, `UPDATE builds SET heartbeat_at = now()
		WHERE claimed_by = $1 AND id = ANY($2) AND status = 'running'`, owner, ids)
	return mapErr(err)
}

// AdoptStale takes over running builds whose owner has not sent a
// heartbeat since before, and returns them.
func (r *BuildRepo) AdoptStale(ctx context.Context, owner string, before time.Time) ([]BuildJob, error) {
	return many[BuildJob](ctx, r.db, `WITH stale AS (
		SELECT id FROM builds WHERE status = 'running' AND (heartbeat_at IS NULL OR heartbeat_at < $2)
		FOR UPDATE SKIP LOCKED)
	UPDATE builds b SET claimed_by = $1, heartbeat_at = now() FROM stale WHERE b.id = stale.id
	RETURNING `+prefixed("b", colsOf[BuildJob]()), owner, before)
}

// SetPlan records a running build's build key and target environment.
func (r *BuildRepo) SetPlan(ctx context.Context, id, buildKey string, environmentID *string) error {
	return execOne(ctx, r.db, `UPDATE builds SET build_key = $2, environment_id = $3 WHERE id = $1`,
		id, buildKey, environmentID)
}

// SetPod records the pod of a running build's attempt.
func (r *BuildRepo) SetPod(ctx context.Context, id, pod string, attempts int) error {
	return execOne(ctx, r.db, `UPDATE builds SET pod_name = $2, attempts = $3 WHERE id = $1 AND status = 'running'`,
		id, pod, attempts)
}

// SetNode records the node the build's pod was scheduled on.
func (r *BuildRepo) SetNode(ctx context.Context, id, node string) error {
	return execOne(ctx, r.db, `UPDATE builds SET node_name = $2 WHERE id = $1`, id, node)
}

// SetImageDigest records the image a server build pushed
// (sha256:<hex>), on the build row.
func (r *BuildRepo) SetImageDigest(ctx context.Context, id, digest string) error {
	return execOne(ctx, r.db, `UPDATE builds SET image_digest = $2 WHERE id = $1`, id, digest)
}

// MarkSucceeded ends a running build successfully (an empty manifestKey,
// a server build, stores NULL). ErrNotFound when the
// build is no longer running (cancelled or superseded meanwhile), in which
// case the caller must not publish its release.
func (r *BuildRepo) MarkSucceeded(ctx context.Context, id string, at time.Time, manifestKey string, reusedReleaseID *string) (BuildJob, error) {
	return one[BuildJob](ctx, r.db, `UPDATE builds SET status = 'succeeded', finished_at = $2, manifest_key = NULLIF($3, ''),
		reused_release_id = $4 WHERE id = $1 AND status = 'running' RETURNING `+colsOf[BuildJob](),
		id, at, manifestKey, reusedReleaseID)
}

// MarkFailed ends a running build as failed with reason. ErrNotFound when
// it is no longer running.
func (r *BuildRepo) MarkFailed(ctx context.Context, id string, at time.Time, reason string) (BuildJob, error) {
	return one[BuildJob](ctx, r.db, `UPDATE builds SET status = 'failed', finished_at = $2, failure_reason = $3
		WHERE id = $1 AND status = 'running' RETURNING `+colsOf[BuildJob](), id, at, reason)
}

// Approve lets a fork build run: an awaiting_approval build becomes queued.
// The caller checks that the approver holds deploy:preview.
func (r *BuildRepo) Approve(ctx context.Context, id, by string, at time.Time) (BuildJob, error) {
	return one[BuildJob](ctx, r.db, `UPDATE builds SET approval = 'approved', approved_by = $2, approved_at = $3,
		status = CASE WHEN status = 'awaiting_approval' THEN 'queued' ELSE status END
		WHERE id = $1 AND from_fork AND approval <> 'approved' RETURNING `+colsOf[BuildJob](), id, by, at)
}

// FindReusable returns the release of the newest succeeded build of
// project with buildKey (its own release or the one it reused), other than
// build exceptID. ErrNotFound when there is none.
func (r *BuildRepo) FindReusable(ctx context.Context, projectID, buildKey, exceptID string) (Release, error) {
	return one[Release](ctx, r.db, `SELECT `+prefixed("r", colsOf[Release]())+` FROM builds b
		JOIN releases r ON r.id = coalesce(b.reused_release_id, b.release_id)
		WHERE b.project_id = $1 AND b.build_key = $2 AND b.status = 'succeeded' AND b.id <> $3
		ORDER BY b.finished_at DESC, b.id DESC LIMIT 1`, projectID, buildKey, exceptID)
}

// FindEnvironmentForBuild returns the environment a build deploys to: the
// project's production environment for a push to the production branch
// (no pull request), else the preview environment of the pull request or
// branch. ErrNotFound when there is none (the build then succeeds without
// a release).
func (r *EnvironmentRepo) FindEnvironmentForBuild(ctx context.Context, projectID, branch string, prNumber *int, production bool) (Environment, error) {
	if production {
		return r.GetProduction(ctx, projectID)
	}
	if prNumber != nil {
		return one[Environment](ctx, r.db, `SELECT `+colsOf[Environment]()+` FROM environments
			WHERE project_id = $1 AND kind = 'preview' AND ref_pr = $2 ORDER BY id DESC LIMIT 1`, projectID, *prNumber)
	}
	return one[Environment](ctx, r.db, `SELECT `+colsOf[Environment]()+` FROM environments
		WHERE project_id = $1 AND kind = 'preview' AND ref_branch = $2 AND ref_pr IS NULL ORDER BY id DESC LIMIT 1`,
		projectID, branch)
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
