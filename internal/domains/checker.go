// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package domains

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/thebluefowl/ployd/internal/db"
)

// OutboxKind is the outbox kind ployd-operator projects into a Domain CR.
const OutboxKind = "domain"

// Event types (contracts/events.schema.json).
const (
	EventVerified  = "domain.verified"
	EventActivated = "domain.activated"
	EventFailed    = "domain.failed"
)

// DefaultInterval is how often every domain is checked.
const DefaultInterval = time.Minute

// Checker runs the DNS check against Postgres's domains.
type Checker struct {
	Store    *db.Store
	Resolver Resolver
	// Target returns where domains must point now (it depends on the
	// install's main domain, which can change).
	Target func(ctx context.Context) (Target, error)
	Log    *slog.Logger
	Now    func() time.Time
	// Concurrency bounds lookups in flight during CheckAll (default 8).
	Concurrency int
	// Timeout bounds one domain's lookups (default 10 s).
	Timeout time.Duration
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Checker) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// CheckDomain checks one domain now and stores the result. A change of
// verification state is written with an outbox row (the operator updates
// the Domain CR, its certificate and listener, and the environment's
// route) and, entering or leaving verified, a domain.verified or
// domain.failed event. A domain that was verified and stops checking out
// becomes error (it leaves the route); before that it stays pending.
func (c *Checker) CheckDomain(ctx context.Context, id string) (db.Domain, error) {
	d, err := c.Store.Domains.Get(ctx, id)
	if err != nil {
		return db.Domain{}, err
	}
	target, err := c.Target(ctx)
	if err != nil {
		return db.Domain{}, err
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	res := Check(lctx, c.Resolver, target, d.Hostname, d.OwnershipValue)
	cancel()
	var out db.Domain
	err = c.Store.WithTx(ctx, func(r *db.Repos) error {
		cur, err := r.Domains.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		next, msg := res.Verification, res.Message
		if res.Temporary {
			next = cur.VerificationState
			if cur.Message != nil && next != Verified {
				msg = *cur.Message
			}
		}
		if next != Verified && (cur.VerificationState == Verified || cur.VerificationState == Failed) {
			next = Failed
		}
		var m *string
		if msg != "" && next != Verified {
			m = &msg
		}
		out, err = r.Domains.SetVerification(ctx, id, next, m, c.now())
		if err != nil || next == cur.VerificationState {
			return err
		}
		if _, err := r.Outbox.Enqueue(ctx, OutboxKind, id); err != nil {
			return err
		}
		switch {
		case next == Verified:
			return emit(ctx, r, EventVerified, out, "")
		case next == Failed && cur.VerificationState == Verified:
			return emit(ctx, r, EventFailed, out, msg)
		}
		return nil
	})
	return out, err
}

// emit writes a domain event as ployd-api.
func emit(ctx context.Context, r *db.Repos, typ string, d db.Domain, msg string) error {
	p, err := r.Projects.Get(ctx, d.ProjectID)
	if err != nil {
		return err
	}
	data := map[string]any{"domainId": d.ID, "hostname": d.Hostname}
	if typ == EventFailed {
		data["message"] = msg
	}
	_, err = r.Events.Insert(ctx, db.Event{Type: typ, TeamID: p.TeamID, ProjectID: &d.ProjectID,
		EnvironmentID: &d.EnvironmentID, Actor: db.EventActor{Type: "system", Name: "ployd-api"}, Data: data})
	return err
}

// CheckAll checks every domain, a few at a time. Failures are logged; the
// first is returned.
func (c *Checker) CheckAll(ctx context.Context) error {
	list, err := c.Store.Domains.ListAll(ctx)
	if err != nil {
		return err
	}
	n := c.Concurrency
	if n <= 0 {
		n = 8
	}
	sem := make(chan struct{}, n)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	for _, d := range list {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(id, host string) {
			defer func() { <-sem; wg.Done() }()
			if _, err := c.CheckDomain(ctx, id); err != nil && !errors.Is(err, db.ErrNotFound) {
				c.log().Warn("domain check failed", "domain", id, "hostname", host, "err", err)
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
			}
		}(d.ID, d.Hostname)
	}
	wg.Wait()
	return first
}

// Run checks every domain every interval (DefaultInterval when zero) until
// ctx ends.
func (c *Checker) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		_ = c.CheckAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
