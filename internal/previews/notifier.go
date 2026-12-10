// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package previews

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
)

// GitHub is what the notifier asks GitHub, as the App's installation.
type GitHub interface {
	// CreateDeployment creates a Deployment of ref in environment and
	// returns its id.
	CreateDeployment(ctx context.Context, installationID int64, owner, repo, ref, environment, description string) (int64, error)
	// SetDeploymentStatus adds a status (in_progress, success, failure,
	// error, inactive) to a Deployment.
	SetDeploymentStatus(ctx context.Context, installationID int64, owner, repo string, id int64, state, environmentURL, description string) error
	// UpsertComment creates a pull request comment (id 0) or edits it, and
	// returns its id.
	UpsertComment(ctx context.Context, installationID int64, owner, repo string, pr int, id int64, body string) (int64, error)
	// SetCommitStatus sets a commit status (error, failure, pending, success).
	SetCommitStatus(ctx context.Context, installationID int64, owner, repo, sha, state, targetURL, description, context string) error
}

// StatusContext is the commit status context Ployd's previews use.
const StatusContext = "ployd/preview"

// Notifier turns preview events into GitHub Deployments, one pull request
// comment updated in place and, when a preview is deleted, its final
// commit status. It follows the events table from a cursor kept in
// Postgres (preview_notifier), so several ployd-api replicas never post
// twice; a GitHub error is logged and not retried.
type Notifier struct {
	Store  *db.Store
	GitHub GitHub
	// Interval is how often new events are read (default 2 s).
	Interval time.Duration
	Logger   *slog.Logger
}

var notifiedTypes = []string{"build.started", "build.failed", "deploy.succeeded", "deploy.failed", "preview.deleted"}

// Run follows events until ctx ends.
func (n *Notifier) Run(ctx context.Context) error {
	if n.Interval <= 0 {
		n.Interval = 2 * time.Second
	}
	if n.Logger == nil {
		n.Logger = slog.Default()
	}
	t := time.NewTicker(n.Interval)
	defer t.Stop()
	for {
		if _, err := n.Step(ctx); err != nil && ctx.Err() == nil {
			n.Logger.Warn("preview notifier", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// Step handles the next batch of events and returns how many it read.
func (n *Notifier) Step(ctx context.Context) (int, error) {
	if n.Logger == nil {
		n.Logger = slog.Default()
	}
	handled := 0
	err := pgx.BeginFunc(ctx, n.Store.Pool, func(tx pgx.Tx) error {
		// Start at the newest event the first time: history is not replayed.
		if _, err := tx.Exec(ctx, `INSERT INTO preview_notifier (id, last_seq)
			SELECT true, coalesce(max(seq), 0) FROM events ON CONFLICT (id) DO NOTHING`); err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRow(ctx, `SELECT last_seq FROM preview_notifier FOR UPDATE`).Scan(&last); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT seq, type, project_id, environment_id, data FROM events
			WHERE seq > $1 ORDER BY seq LIMIT 100`, last)
		if err != nil {
			return err
		}
		type ev struct {
			seq     int64
			typ     string
			project *string
			env     *string
			data    map[string]any
		}
		var evs []ev
		for rows.Next() {
			var e ev
			if err := rows.Scan(&e.seq, &e.typ, &e.project, &e.env, &e.data); err != nil {
				rows.Close()
				return err
			}
			evs = append(evs, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range evs {
			last = e.seq
			handled++
			if !contains(notifiedTypes, e.typ) {
				continue
			}
			if e.env == nil && e.project != nil {
				// build.started names no environment yet: the build's own.
				e.env = buildEnv(ctx, tx, *e.project, e.data)
			}
			if e.env == nil {
				continue
			}
			if err := n.handle(ctx, tx, e.typ, *e.env, e.data); err != nil {
				n.Logger.Warn("preview notifier: github", "event", e.typ, "environment", *e.env, "err", err)
			}
		}
		_, err = tx.Exec(ctx, `UPDATE preview_notifier SET last_seq = $1`, last)
		return err
	})
	return handled, err
}

// buildEnv is the live preview a build event is about (by its pull
// request, else its branch), or nil.
func buildEnv(ctx context.Context, tx pgx.Tx, projectID string, data map[string]any) *string {
	var pr *int64
	if v, ok := data["pullRequest"].(float64); ok {
		n := int64(v)
		pr = &n
	}
	branch, _ := data["branch"].(string)
	var id string
	if err := tx.QueryRow(ctx, `SELECT id FROM environments WHERE project_id = $1 AND kind = 'preview'
		AND state <> 'deleted' AND (ref_pr = $2::bigint OR ($2::bigint IS NULL AND ref_pr IS NULL AND ref_branch = $3))
		ORDER BY id DESC LIMIT 1`, projectID, pr, branch).Scan(&id); err != nil {
		return nil
	}
	return &id
}

type notifyEnv struct {
	id, hostname, owner, repo, kind, state string
	branch, headSHA                        *string
	pr                                     *int
	installation                           int64
	deployment, comment                    *int64
}

func (n *Notifier) handle(ctx context.Context, tx pgx.Tx, typ, envID string, data map[string]any) error {
	var e notifyEnv
	err := tx.QueryRow(ctx, `SELECT e.id, e.hostname, p.repo_owner, p.repo_name, e.kind, e.state, e.ref_branch,
		e.head_sha, e.ref_pr, p.repo_installation_id, e.github_deployment_id, e.github_comment_id
		FROM environments e JOIN projects p ON p.id = e.project_id WHERE e.id = $1 FOR UPDATE OF e`, envID).Scan(
		&e.id, &e.hostname, &e.owner, &e.repo, &e.kind, &e.state, &e.branch, &e.headSHA, &e.pr, &e.installation,
		&e.deployment, &e.comment)
	if err != nil {
		return err
	}
	if e.kind != "preview" {
		return nil
	}
	sha, _ := data["commitSha"].(string)
	if sha == "" && e.headSHA != nil {
		sha = *e.headSHA
	}
	url := "https://" + e.hostname + "/"
	gh := n.GitHub
	deployment := func(state, desc, envURL string) error {
		if e.deployment == nil {
			if sha == "" {
				return nil
			}
			id, err := gh.CreateDeployment(ctx, e.installation, e.owner, e.repo, sha, "Preview "+e.hostname, desc)
			if err != nil {
				return err
			}
			e.deployment = &id
			if _, err := tx.Exec(ctx, `UPDATE environments SET github_deployment_id = $2 WHERE id = $1`, e.id, id); err != nil {
				return err
			}
		}
		return gh.SetDeploymentStatus(ctx, e.installation, e.owner, e.repo, *e.deployment, state, envURL, desc)
	}
	comment := func(state string) error {
		if e.pr == nil {
			return nil
		}
		var id int64
		if e.comment != nil {
			id = *e.comment
		}
		nid, err := gh.UpsertComment(ctx, e.installation, e.owner, e.repo, *e.pr, id, commentBody(state, url, sha, e))
		if err != nil {
			return err
		}
		if nid != id {
			_, err = tx.Exec(ctx, `UPDATE environments SET github_comment_id = $2 WHERE id = $1`, e.id, nid)
		}
		return err
	}
	var errs []string
	keep := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	switch typ {
	case "build.started":
		// A new build starts a new Deployment (GitHub keeps one per commit).
		e.deployment = nil
		keep(deployment("in_progress", "Building the preview", ""))
		keep(comment("Building"))
	case "build.failed":
		if reason, _ := data["reason"].(string); reason == "superseded" || reason == "cancelled" {
			return nil
		}
		keep(deployment("failure", "The build failed", ""))
		keep(comment("Build failed"))
	case "deploy.succeeded":
		keep(deployment("success", "Preview ready", url))
		keep(comment("Ready"))
	case "deploy.failed":
		keep(deployment("failure", "The preview did not start", ""))
		keep(comment("Failed to start"))
	case "preview.deleted":
		if e.deployment != nil {
			keep(gh.SetDeploymentStatus(ctx, e.installation, e.owner, e.repo, *e.deployment, "inactive", "", "Preview deleted"))
		}
		keep(comment("Deleted"))
		if sha != "" {
			reason, _ := data["reason"].(string)
			keep(gh.SetCommitStatus(ctx, e.installation, e.owner, e.repo, sha, "success", "",
				"Preview deleted ("+strings.ReplaceAll(reason, "_", " ")+")", StatusContext))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func commentBody(state, url, sha string, e notifyEnv) string {
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	var b strings.Builder
	b.WriteString("**Ployd preview**\n\n| | |\n|---|---|\n")
	fmt.Fprintf(&b, "| State | %s |\n", state)
	if state != "Deleted" {
		fmt.Fprintf(&b, "| Preview | %s |\n", url)
	}
	if short != "" {
		fmt.Fprintf(&b, "| Commit | `%s` |\n", short)
	}
	if e.branch != nil {
		fmt.Fprintf(&b, "| Branch | `%s` |\n", *e.branch)
	}
	b.WriteString("\n<!-- ployd-preview:" + e.id + " -->\n")
	return b.String()
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
