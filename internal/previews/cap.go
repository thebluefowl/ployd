// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package previews

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thebluefowl/ployd/internal/db"
)

// capLock is the advisory lock every cap decision takes ("ployd_ca").
const capLock int64 = 0x706c6f79645f6361

// Outcome is what a wake ended in (edge.proto WakeOutcome).
type Outcome string

const (
	Running Outcome = "running" // already awake and serving
	Waking  Outcome = "waking"  // asked now, or already on its way
	Queued  Outcome = "queued"  // the cap is full (queue mode, or nothing to evict)
	Failed  Outcome = "failed"  // unknown, deleted or failed environment
)

// WakeResult is the result of Wake.
type WakeResult struct {
	Outcome Outcome
	// Evicted is the preview put to sleep to make room, if any.
	Evicted string
	Message string
}

// serverPreviewSQL selects the awake server-app previews: what the cap
// counts.
const serverPreviewSQL = `FROM environments e JOIN releases r ON r.id = e.current_release_id
	WHERE e.kind = 'preview' AND e.state <> 'deleted' AND NOT e.asleep AND r.workload IN ('node-server', 'image')`

// sleepable is the states in which an awake preview may be evicted or put to
// sleep when idle. A failed preview still runs the previous release's pods
// and is counted by the cap, so it must be sleepable too or it holds its slot
// until it is deleted.
const sleepable = `e.state IN ('running', 'failed')`

func lock(ctx context.Context, q db.DBTX) error {
	_, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, capLock)
	return err
}

// Awake counts the awake server-app previews other than except.
func Awake(ctx context.Context, q db.DBTX, except string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) `+serverPreviewSQL+` AND e.id <> $1`, except).Scan(&n)
	return n, err
}

type envRow struct {
	id, projectID, teamID, kind, state string
	asleep                             bool
	workload                           *string
}

func getEnv(ctx context.Context, q db.DBTX, id string) (envRow, error) {
	var e envRow
	err := q.QueryRow(ctx, `SELECT e.id, e.project_id, p.team_id, e.kind, e.state, e.asleep, r.workload
		FROM environments e JOIN projects p ON p.id = e.project_id
		LEFT JOIN releases r ON r.id = e.current_release_id
		WHERE e.id = $1 FOR UPDATE OF e`, id).Scan(&e.id, &e.projectID, &e.teamID, &e.kind, &e.state, &e.asleep, &e.workload)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, db.ErrNotFound
	}
	return e, err
}

func (e envRow) server() bool {
	return e.workload != nil && (*e.workload == "node-server" || *e.workload == "image")
}

// Wake asks for a preview to be awake, subject to the cap. Used by the
// edge's Wake RPC and by wakeEnvironment. Calling it again while the
// preview wakes is harmless.
func Wake(ctx context.Context, store *db.Store, envID string, set Settings) (WakeResult, error) {
	var res WakeResult
	err := pgx.BeginFunc(ctx, store.Pool, func(tx pgx.Tx) error {
		var err error
		res, err = wakeTx(ctx, tx, envID, set.norm())
		return err
	})
	return res, err
}

func wakeTx(ctx context.Context, q db.DBTX, envID string, set Settings) (WakeResult, error) {
	if err := lock(ctx, q); err != nil {
		return WakeResult{}, err
	}
	e, err := getEnv(ctx, q, envID)
	if errors.Is(err, db.ErrNotFound) {
		return WakeResult{Outcome: Failed, Message: "environment is unknown"}, nil
	}
	if err != nil {
		return WakeResult{}, err
	}
	if e.state == "deleted" || e.state == "failed" {
		return WakeResult{Outcome: Failed, Message: "environment is " + e.state}, nil
	}
	if !e.asleep {
		switch e.state {
		case "running":
			return WakeResult{Outcome: Running}, nil
		case "queued":
			return WakeResult{Outcome: Queued}, nil
		}
		return WakeResult{Outcome: Waking}, nil
	}
	if e.kind != "preview" || !e.server() {
		// Only server-app previews count; anything else just wakes.
		return WakeResult{Outcome: Waking}, setAwake(ctx, q, e.id)
	}
	n, err := Awake(ctx, q, e.id)
	if err != nil {
		return WakeResult{}, err
	}
	res := WakeResult{Outcome: Waking}
	if n >= set.Max {
		victim := ""
		if set.WhenFull == WhenFullSleepLRU {
			if victim, err = evictLRU(ctx, q, e.id); err != nil {
				return WakeResult{}, err
			}
		}
		if victim == "" {
			if _, err := q.Exec(ctx, `UPDATE environments SET state = 'queued', queued_at = coalesce(queued_at, now()),
				updated_at = now() WHERE id = $1`, e.id); err != nil {
				return WakeResult{}, err
			}
			if err := notifyEdge(ctx, q); err != nil {
				return WakeResult{}, err
			}
			return WakeResult{Outcome: Queued, Message: fmt.Sprintf("%d of %d previews are awake", n, set.Max)}, nil
		}
		res.Evicted = victim
	}
	return res, setAwake(ctx, q, e.id)
}

// setAwake flips a preview awake; the operator scales it up and, once it
// serves, writes preview.woken.
func setAwake(ctx context.Context, q db.DBTX, id string) error {
	if _, err := q.Exec(ctx, `UPDATE environments SET asleep = false, state = 'waking', woken_at = now(),
		queued_at = NULL, updated_at = now() WHERE id = $1`, id); err != nil {
		return err
	}
	if err := notifyEdge(ctx, q); err != nil {
		return err
	}
	return outbox(ctx, q, id)
}

// notifyEdge announces a preview state change that writes no event
// (waking, queued, starting asleep) on the events channel, so the edge
// control server recomputes its route map at once instead of at its next
// resync (30 s) and ployd-edge stops holding requests promptly. Listeners
// treat the payload as a hint; an empty one carries no event id.
// Delivered when the transaction commits.
func notifyEdge(ctx context.Context, q db.DBTX) error {
	if _, err := q.Exec(ctx, `SELECT pg_notify($1, '')`, db.EventsChannel); err != nil {
		return fmt.Errorf("previews: notify: %w", err)
	}
	return nil
}

func outbox(ctx context.Context, q db.DBTX, envID string) error {
	if _, err := q.Exec(ctx, `INSERT INTO outbox (kind, object_id) VALUES ('environment', $1)`, envID); err != nil {
		return fmt.Errorf("previews: outbox: %w", err)
	}
	return nil
}

// event writes an event about environment envID (team and project from
// its row).
func event(ctx context.Context, q db.DBTX, typ, envID string, actor db.EventActor, data map[string]any) error {
	if _, err := q.Exec(ctx, `INSERT INTO events (id, type, team_id, project_id, environment_id, actor, data)
		SELECT $1, $2, p.team_id, p.id, e.id, $4, $5 FROM environments e JOIN projects p ON p.id = e.project_id
		WHERE e.id = $3`, db.NewID(db.PrefixEvent), typ, envID, actor, data); err != nil {
		return fmt.Errorf("previews: insert %s: %w", typ, err)
	}
	return nil
}

var system = db.EventActor{Type: "system", Name: "ployd-api"}

// evictLRU puts the least recently used idle server-app preview (other
// than except) to sleep and returns its id, or "" when none is idle: one
// is idle when it serves (running), has no open connection and no request
// for MinIdle.
func evictLRU(ctx context.Context, q db.DBTX, except string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT e.id `+serverPreviewSQL+` AND e.id <> $1 AND `+sleepable+`
		AND e.open_connections = 0 AND coalesce(e.last_request_at, '-infinity') < now() - make_interval(secs => $2)
		ORDER BY coalesce(e.last_request_at, e.deployed_at, e.created_at), e.id LIMIT 1 FOR UPDATE OF e`,
		except, MinIdle.Seconds()).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id, sleep(ctx, q, id, "evicted", nil)
}

// sleep puts a preview to sleep (the operator scales it to zero) and
// writes preview.slept.
func sleep(ctx context.Context, q db.DBTX, id, reason string, idle *time.Duration) error {
	if _, err := q.Exec(ctx, `UPDATE environments SET asleep = true, state = 'sleeping', queued_at = NULL,
		woken_at = NULL, updated_at = now() WHERE id = $1`, id); err != nil {
		return err
	}
	if err := outbox(ctx, q, id); err != nil {
		return err
	}
	data := map[string]any{"reason": reason}
	if idle != nil {
		data["idleSeconds"] = int64(idle.Seconds())
	}
	return event(ctx, q, "preview.slept", id, system, data)
}

// AdmitDeploy applies the cap when a release is published to a preview
// (ployd-build, inside its publish transaction, after the environment
// points at the release). An awake server-app preview beyond the cap
// either makes room (sleep_lru) or starts asleep; the edge wakes it on
// its first request.
func AdmitDeploy(ctx context.Context, q db.DBTX, envID string, set Settings) error {
	set = set.norm()
	if err := lock(ctx, q); err != nil {
		return err
	}
	e, err := getEnv(ctx, q, envID)
	if err != nil {
		return err
	}
	if e.kind != "preview" || !e.server() || e.asleep || e.state == "deleted" {
		return nil
	}
	n, err := Awake(ctx, q, e.id)
	if err != nil || n < set.Max {
		return err
	}
	if set.WhenFull == WhenFullSleepLRU {
		victim, err := evictLRU(ctx, q, e.id)
		if err != nil || victim != "" {
			return err
		}
	}
	if _, err = q.Exec(ctx, `UPDATE environments SET asleep = true, state = 'sleeping', updated_at = now() WHERE id = $1`, e.id); err != nil {
		return err
	}
	return notifyEdge(ctx, q)
}

// Delete marks a preview deleted (the operator removes its objects) and
// writes preview.deleted; reason is one of the event's reasons. Deleting a
// deleted preview does nothing. A freed slot goes to the oldest queued
// preview.
func Delete(ctx context.Context, q db.DBTX, envID, reason string, actor db.EventActor, set Settings) (bool, error) {
	if err := lock(ctx, q); err != nil {
		return false, err
	}
	e, err := getEnv(ctx, q, envID)
	if err != nil {
		return false, err
	}
	if e.kind != "preview" {
		return false, errors.New("previews: only previews are deleted")
	}
	if e.state == "deleted" {
		return false, nil
	}
	if _, err := q.Exec(ctx, `UPDATE environments SET state = 'deleted', asleep = true, queued_at = NULL,
		open_connections = 0, updated_at = now() WHERE id = $1`, e.id); err != nil {
		return false, err
	}
	// Builds that have not started yet are pointless now.
	if _, err := q.Exec(ctx, `UPDATE builds b SET status = 'cancelled', failure_reason = 'preview deleted',
		finished_at = now() FROM environments e
		WHERE e.id = $1 AND b.project_id = e.project_id AND b.status IN ('queued', 'awaiting_approval')
		  AND ((e.ref_pr IS NOT NULL AND b.pr_number = e.ref_pr)
		    OR (e.ref_pr IS NULL AND b.pr_number IS NULL AND b.branch = e.ref_branch))`, e.id); err != nil {
		return false, err
	}
	if err := outbox(ctx, q, e.id); err != nil {
		return false, err
	}
	if err := event(ctx, q, "preview.deleted", e.id, actor, map[string]any{"reason": reason}); err != nil {
		return false, err
	}
	return true, wakeQueued(ctx, q, set.norm())
}

// wakeQueued wakes queued previews, oldest first, while there is room.
func wakeQueued(ctx context.Context, q db.DBTX, set Settings) error {
	for {
		n, err := Awake(ctx, q, "")
		if err != nil || n >= set.Max {
			return err
		}
		var id string
		err = q.QueryRow(ctx, `SELECT id FROM environments WHERE kind = 'preview' AND state <> 'deleted' AND asleep
			AND queued_at IS NOT NULL ORDER BY queued_at, id LIMIT 1 FOR UPDATE`).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := setAwake(ctx, q, id); err != nil {
			return err
		}
	}
}

// SweepResult says what one sweep did.
type SweepResult struct {
	Slept   []string
	Deleted []string
}

// Sweep puts idle server-app previews to sleep (no request and no open
// connection for IdleMinutes since they last served or woke), deletes
// previews with no push for InactiveAfter, and wakes queued previews that
// now fit. ployd-api runs it every minute.
func Sweep(ctx context.Context, store *db.Store, set Settings, now time.Time) (SweepResult, error) {
	set = set.norm()
	var res SweepResult
	err := pgx.BeginFunc(ctx, store.Pool, func(tx pgx.Tx) error {
		res = SweepResult{}
		if err := lock(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT e.id, extract(epoch FROM $1 - greatest(coalesce(e.last_request_at, '-infinity'),
			coalesce(e.woken_at, '-infinity'), coalesce(e.deployed_at, '-infinity'), e.created_at))::bigint `+serverPreviewSQL+`
			AND `+sleepable+` AND e.open_connections = 0
			AND greatest(coalesce(e.last_request_at, '-infinity'), coalesce(e.woken_at, '-infinity'),
			    coalesce(e.deployed_at, '-infinity'), e.created_at) < $1 - make_interval(mins => $2)`,
			now, set.IdleMinutes)
		if err != nil {
			return err
		}
		type idle struct {
			id    string
			since time.Duration
		}
		var sleepy []idle
		for rows.Next() {
			var i idle
			var secs int64
			if err := rows.Scan(&i.id, &secs); err != nil {
				rows.Close()
				return err
			}
			i.since = time.Duration(secs) * time.Second
			sleepy = append(sleepy, i)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, i := range sleepy {
			if err := sleep(ctx, tx, i.id, "idle", &i.since); err != nil {
				return err
			}
			res.Slept = append(res.Slept, i.id)
		}
		stale, err := ids(ctx, tx, `SELECT id FROM environments WHERE kind = 'preview' AND state <> 'deleted'
			AND coalesce(last_push_at, created_at) < $1 ORDER BY id`, now.Add(-InactiveAfter))
		if err != nil {
			return err
		}
		for _, id := range stale {
			if _, err := Delete(ctx, tx, id, "inactive", system, set); err != nil {
				return err
			}
			res.Deleted = append(res.Deleted, id)
		}
		return wakeQueued(ctx, tx, set)
	})
	return res, err
}

func ids(ctx context.Context, q db.DBTX, sql string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Traffic is one environment's counts from an edge's ReportTraffic.
type Traffic struct {
	EnvironmentID   string
	Requests        uint64
	OpenConnections uint32
}

// RecordTraffic stores what an edge replica saw: a preview with requests
// was used now, and its open connections keep it awake. (Several replicas
// report separately; the newest report of open connections wins, which a
// 10 s report period keeps close enough.)
func RecordTraffic(ctx context.Context, q db.DBTX, at time.Time, ts []Traffic) error {
	if len(ts) == 0 {
		return nil
	}
	envs := make([]string, len(ts))
	reqs := make([]int64, len(ts))
	open := make([]int32, len(ts))
	for i, t := range ts {
		envs[i] = t.EnvironmentID
		reqs[i] = int64(min(t.Requests, 1<<62))        //nolint:gosec // bounded above
		open[i] = int32(min(t.OpenConnections, 1<<30)) //nolint:gosec // bounded above
	}
	_, err := q.Exec(ctx, `UPDATE environments e SET
		last_request_at = CASE WHEN t.requests > 0 OR t.open > 0 THEN greatest(e.last_request_at, $1) ELSE e.last_request_at END,
		open_connections = t.open
		FROM unnest($2::text[], $3::bigint[], $4::int[]) AS t(id, requests, open)
		WHERE e.id = t.id AND e.state <> 'deleted'`, at, envs, reqs, open)
	return err
}
