// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thebluefowl/ployd/internal/alerting"
	"github.com/thebluefowl/ployd/internal/db"
)

// OutboxChannel is the NOTIFY channel migration 00030 announces each new
// outbox row on.
const OutboxChannel = "ployd_outbox"

// Outbox is the outbox reconciler: it claims unprocessed outbox rows
// (written in the same transaction as the change they name), projects each
// into CRs and marks it processed. It wakes on NOTIFY ployd_outbox and
// polls every Poll as a fallback; every Resync it projects everything in
// Postgres again, which recreates CRs deleted by hand. It runs only on the
// leader.
type Outbox struct {
	Store     *Store
	Projector *Projector
	Log       logr.Logger
	// Poll is the fallback polling interval (default 5 s).
	Poll time.Duration
	// Resync is the full resync interval (default 10 min; negative turns
	// it off). One runs at start.
	Resync time.Duration
	// Batch is how many rows one transaction claims (default 50).
	Batch int

	// failing remembers rows whose projection failed, so a poison row backs
	// off instead of being retried on every pass. Only Drain (one goroutine)
	// touches it.
	failing map[int64]outboxFailure
}

// outboxFailure is a failing row's attempts and when it may run again.
type outboxFailure struct {
	attempts int
	next     time.Time
}

// maxOutboxClaim bounds how far Drain widens a claim to get past failing rows.
const maxOutboxClaim = 1000

// outboxBackoff is the wait after attempts failures: 5 s doubling to 5 min.
func outboxBackoff(attempts int) time.Duration {
	return min(5*time.Second<<min(attempts, 6), 5*time.Minute)
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (o *Outbox) NeedLeaderElection() bool { return true }

// Start implements manager.Runnable: it runs until ctx ends.
func (o *Outbox) Start(ctx context.Context) error {
	poll, resync := o.Poll, o.Resync
	if poll <= 0 {
		poll = 5 * time.Second
	}
	if resync == 0 {
		resync = 10 * time.Minute
	}
	wake := make(chan struct{}, 1)
	go o.listen(ctx, wake)
	if resync > 0 {
		go func() {
			t := time.NewTicker(resync)
			defer t.Stop()
			for {
				o.ResyncAll(ctx)
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		if err := o.Drain(ctx); err != nil && ctx.Err() == nil {
			o.Log.Error(err, "outbox drain")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-t.C:
		}
	}
}

// listen holds a LISTEN connection and pokes wake on every notification,
// reconnecting after errors.
func (o *Outbox) listen(ctx context.Context, wake chan<- struct{}) {
	for ctx.Err() == nil {
		err := listenOnce(ctx, o.Store.DB.Pool, func() {
			select {
			case wake <- struct{}{}:
			default:
			}
		})
		if ctx.Err() != nil {
			return
		}
		o.Log.Error(err, "outbox listen; retrying")
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

func listenOnce(ctx context.Context, pool *pgxpool.Pool, poke func()) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+OutboxChannel); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "UNLISTEN "+OutboxChannel) }()
	poke() // catch rows written before LISTEN
	for {
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			return err
		}
		poke()
	}
}

// Drain processes outbox rows until none is left (or only failing ones). A
// claim is the oldest rows first, so when a whole claim fails or waits in
// backoff the next one is wider: later rows are not starved by poison rows.
func (o *Outbox) Drain(ctx context.Context) error {
	limit := o.batchSize()
	for {
		claimed, done, err := o.batch(ctx, limit)
		if err != nil {
			return err
		}
		if claimed < limit {
			return nil
		}
		if done == 0 {
			if limit >= maxOutboxClaim {
				return nil
			}
			limit = min(limit*2, maxOutboxClaim)
		}
	}
}

func (o *Outbox) batchSize() int {
	if o.Batch > 0 {
		return o.Batch
	}
	return 50
}

// batch claims one batch in a transaction, projects each row and marks the
// ones that worked (and unknown kinds, which are dropped) processed. A row
// whose projection failed stays for the next pass. Projection is
// idempotent, so applying the same row twice is harmless.
func (o *Outbox) batch(ctx context.Context, limit int) (claimed, done int, err error) {
	err = o.Store.DB.WithTx(ctx, func(r *db.Repos) error {
		entries, err := r.Outbox.Claim(ctx, limit)
		if err != nil {
			return err
		}
		claimed = len(entries)
		var ok []int64
		applied := map[[2]string]error{}
		if o.failing == nil {
			o.failing = map[int64]outboxFailure{}
		}
		now := time.Now()
		for _, e := range entries {
			if f, ok := o.failing[e.ID]; ok && now.Before(f.next) {
				continue // backing off
			}
			key := [2]string{e.Kind, e.ObjectID}
			err, seen := applied[key]
			if !seen {
				err = o.Projector.Apply(ctx, e.Kind, e.ObjectID)
				applied[key] = err
			}
			switch {
			case err == nil:
				outboxAppliedTotal.WithLabelValues(e.Kind, "ok").Inc()
				ok = append(ok, e.ID)
			case errors.Is(err, errUnknownKind):
				outboxAppliedTotal.WithLabelValues("unknown", "dropped").Inc()
				o.Log.Info("dropping outbox row of unknown kind", "id", e.ID, "kind", e.Kind)
				ok = append(ok, e.ID)
			default:
				outboxAppliedTotal.WithLabelValues(e.Kind, "error").Inc()
				f := o.failing[e.ID]
				f.attempts++
				f.next = now.Add(outboxBackoff(f.attempts))
				o.failing[e.ID] = f
				o.Log.Error(err, "outbox apply", "id", e.ID, "kind", e.Kind, "object", e.ObjectID)
			}
		}
		done = len(ok)
		if len(ok) == 0 {
			return nil
		}
		if err := r.Outbox.MarkProcessed(ctx, ok...); err != nil {
			return err
		}
		for _, id := range ok {
			delete(o.failing, id)
		}
		return nil
	})
	return claimed, done, err
}

// ResyncAll projects every team, project, environment, unpruned release and
// job in Postgres, logging (not returning) failures.
func (o *Outbox) ResyncAll(ctx context.Context) {
	projects, envs, releases, err := o.Store.AllIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			resyncsTotal.WithLabelValues("error").Inc()
			o.Log.Error(err, "resync: list")
		}
		return
	}
	jobIDs, err := o.Store.JobIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			resyncsTotal.WithLabelValues("error").Inc()
			o.Log.Error(err, "resync: list jobs")
		}
		return
	}
	domainIDs, err := o.Store.DomainIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			resyncsTotal.WithLabelValues("error").Inc()
			o.Log.Error(err, "resync: list domains")
		}
		return
	}
	failed := 0
	// Teams first: every team gets its namespace, quota and policies,
	// whether it has projects or not.
	if err := o.Projector.resyncTeams(ctx, func(id string, err error) {
		failed++
		o.Log.Error(err, "resync", "kind", "team", "id", id)
	}); err != nil {
		if ctx.Err() != nil {
			return
		}
		failed++
		o.Log.Error(err, "resync: list teams")
	}
	for _, set := range []struct {
		kind string
		ids  []string
	}{{"project", projects}, {"environment", envs}, {"release", releases}, {"job", jobIDs}, {"domain", domainIDs},
		{alerting.OutboxKind, []string{alerting.OutboxObject}}} {
		for _, id := range set.ids {
			if err := o.Projector.Apply(ctx, set.kind, id); err != nil {
				if ctx.Err() != nil {
					return
				}
				failed++
				o.Log.Error(err, "resync", "kind", set.kind, "id", id)
			}
		}
	}
	if failed > 0 {
		resyncsTotal.WithLabelValues("error").Inc()
	} else {
		resyncsTotal.WithLabelValues("ok").Inc()
	}
}
