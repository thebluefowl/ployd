// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package previews

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
)

// Ref is what a preview follows: a pull request (PR set; Branch is its
// head branch) or one branch.
type Ref struct {
	PR       *int
	Branch   string
	FromFork bool
	SHA      string
}

// ErrNoDomain means the install has no domain to put previews under.
var ErrNoDomain = errors.New("previews: the install has no main or preview domain")

// Find returns the newest preview environment of ref, in any state.
func Find(ctx context.Context, rp *db.Repos, projectID string, ref Ref) (db.Environment, error) {
	var id string
	var err error
	if ref.PR != nil {
		err = rp.DB().QueryRow(ctx, `SELECT id FROM environments WHERE project_id = $1 AND kind = 'preview'
			AND ref_pr = $2 ORDER BY id DESC LIMIT 1`, projectID, *ref.PR).Scan(&id)
	} else {
		err = rp.DB().QueryRow(ctx, `SELECT id FROM environments WHERE project_id = $1 AND kind = 'preview'
			AND ref_pr IS NULL AND ref_branch = $2 ORDER BY id DESC LIMIT 1`, projectID, ref.Branch).Scan(&id)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.Environment{}, db.ErrNotFound
		}
		return db.Environment{}, err
	}
	return rp.Environments.Get(ctx, id)
}

// Ensure returns the preview of ref for a new push, creating it (or
// bringing a deleted one back) when needed; created reports that, and a
// preview.created event and an outbox row were written. domain is the
// preview domain (the main domain when there is no separate one).
func Ensure(ctx context.Context, rp *db.Repos, p db.Project, domain string, ref Ref, now time.Time) (db.Environment, bool, error) {
	e, err := Find(ctx, rp, p.ID, ref)
	switch {
	case err == nil && e.State != "deleted":
		if _, err := rp.DB().Exec(ctx, `UPDATE environments SET last_push_at = $2, head_sha = $3, from_fork = $4,
			ref_branch = $5, updated_at = now() WHERE id = $1`, e.ID, now, ref.SHA, ref.FromFork, ref.Branch); err != nil {
			return e, false, err
		}
		e, err = rp.Environments.Get(ctx, e.ID)
		return e, false, err
	case err == nil:
		// Reopened or pushed again after it was deleted: the same
		// hostname comes back, without the old release.
		if _, err := rp.DB().Exec(ctx, `UPDATE environments SET state = 'building', asleep = false, queued_at = NULL,
			woken_at = NULL, current_release_id = NULL, deployed_release_id = NULL, failed_release_id = NULL,
			open_connections = 0, github_deployment_id = NULL, github_comment_id = NULL,
			last_push_at = $2, head_sha = $3, from_fork = $4, ref_branch = $5, updated_at = now() WHERE id = $1`,
			e.ID, now, ref.SHA, ref.FromFork, ref.Branch); err != nil {
			return e, false, err
		}
		if e, err = rp.Environments.Get(ctx, e.ID); err != nil {
			return e, false, err
		}
	case errors.Is(err, db.ErrNotFound):
		if domain == "" {
			return e, false, ErrNoDomain
		}
		host := BranchHostname(p.Slug, ref.Branch, domain)
		if ref.PR != nil {
			host = PRHostname(p.Slug, *ref.PR, domain)
		}
		// "<slug>-pr-3" is also project "<slug>"'s branch preview of branch
		// "b-pr-3" when another project is "<slug>-b": if another project
		// holds the name, take one made unique by this project's ID, so one
		// team cannot block another's previews.
		if _, herr := rp.Environments.GetByHostname(ctx, host); herr == nil {
			host = uniqueHostname(host, p.ID)
		} else if !errors.Is(herr, db.ErrNotFound) {
			return e, false, herr
		}
		branch := ref.Branch
		sha := ref.SHA
		if e, err = rp.Environments.Create(ctx, db.Environment{ProjectID: p.ID, Kind: "preview", RefBranch: &branch,
			RefPR: ref.PR, Hostname: host, FromFork: ref.FromFork, LastPushAt: &now, HeadSHA: &sha}); err != nil {
			return e, false, err
		}
	default:
		return e, false, err
	}
	if _, err := rp.Outbox.Enqueue(ctx, "environment", e.ID); err != nil {
		return e, false, err
	}
	data := map[string]any{"hostname": e.Hostname, "branch": ref.Branch}
	if ref.PR != nil {
		data["pullRequest"] = *ref.PR
	}
	if err := event(ctx, rp.DB(), "preview.created", e.ID, db.EventActor{Type: "github"}, data); err != nil {
		return e, false, err
	}
	return e, true, nil
}

// Wanted says whether a project's preview mode wants a preview for ref.
func Wanted(p db.Project, ref Ref) bool {
	switch p.PreviewMode {
	case "pr":
		return ref.PR != nil
	case "branch":
		return ref.PR == nil && p.PreviewBranch != nil && *p.PreviewBranch == ref.Branch &&
			ref.Branch != p.ProductionBranch
	}
	return false
}
