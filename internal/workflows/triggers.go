// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package workflows

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/jobs"
)

// MaxHookBody bounds a webhook delivery.
const MaxHookBody = 1 << 20

// DefaultSignatureHeader carries a webhook's HMAC unless the trigger names
// another header.
const DefaultSignatureHeader = "X-Ployd-Signature"

// maxEventDepth stops workflows that start workflows through events.
const maxEventDepth = 3

func parseSchedule(spec, tz string) (cron.Schedule, error) { return jobs.ParseSchedule(spec, tz) }

// VerifySignature reports whether header is the hex HMAC-SHA256 of body
// under secret (an optional "sha256=" prefix is ignored), compared in
// constant time.
func VerifySignature(secret, header string, body []byte) bool {
	got, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(header), "sha256="))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), got)
}

// Webhook handles a delivery to workflow id: unknown, disabled and
// non-webhook workflows are all ErrNotFound, a missing or wrong signature
// (when the trigger asks for one) is ErrBadSignature. The trigger input is
// {"body": the JSON body (or the text), "headers": ..., "query": ...};
// credentials and the signature are left out of the headers.
func (e *Engine) Webhook(ctx context.Context, id string, h http.Header, q url.Values, body []byte) (db.WorkflowRun, error) {
	wf, err := e.cfg.Store.Workflows.Get(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.WorkflowRun{}, ErrNotFound
		}
		return db.WorkflowRun{}, err
	}
	def, err := FromColumns(wf.Graph, wf.Trigger)
	if err != nil || !wf.Enabled || def.Trigger.Type != TriggerWebhook {
		return db.WorkflowRun{}, ErrNotFound
	}
	sigHeader := http.CanonicalHeaderKey(def.Trigger.SignatureHeader)
	if sigHeader == "" {
		sigHeader = DefaultSignatureHeader
	}
	if name := def.Trigger.HMACSecret; name != "" {
		secrets, err := e.cfg.Store.Workflows.Secrets(ctx, wf.ID)
		if err != nil {
			return db.WorkflowRun{}, err
		}
		if secrets[name] == "" || !VerifySignature(secrets[name], h.Get(sigHeader), body) {
			return db.WorkflowRun{}, ErrBadSignature
		}
	}
	headers := map[string]any{}
	for k := range h {
		switch k {
		case "Authorization", "Cookie", "Proxy-Authorization", sigHeader:
		default:
			headers[k] = h.Get(k)
		}
	}
	query := map[string]any{}
	for k := range q {
		query[k] = q.Get(k)
	}
	var parsed any = string(body)
	var j any
	if json.Unmarshal(body, &j) == nil {
		parsed = j
	}
	return e.Start(ctx, wf, TriggerWebhook, map[string]any{"body": parsed, "headers": headers, "query": query}, "")
}

// dispatchEvents starts event workflows from the events table until ctx
// ends. Every replica does it; the dedupe key (event id) keeps it to one
// run per event and workflow. It starts at the events of the last ten
// minutes, so a restart loses nothing shorter than that.
func (e *Engine) dispatchEvents(ctx context.Context) {
	st := e.cfg.Store
	cursor, err := st.Events.SeqSince(ctx, time.Now().Add(-10*time.Minute))
	for err != nil && ctx.Err() == nil {
		e.cfg.Log.Warn("workflow events: cursor", "err", err)
		sleep(ctx, 2*time.Second)
		cursor, err = st.Events.SeqSince(ctx, time.Now().Add(-10*time.Minute))
	}
	kick := make(chan struct{}, 1)
	go func() {
		for ctx.Err() == nil {
			err := st.ListenEvents(ctx, nil, func(string) error {
				select {
				case kick <- struct{}{}:
				default:
				}
				return nil
			})
			if ctx.Err() == nil {
				e.cfg.Log.Warn("workflow events: listener stopped; reconnecting", "err", err)
				sleep(ctx, 2*time.Second)
			}
		}
	}()
	tick := time.NewTicker(5 * time.Second) // NOTIFY is an optimisation, polling is the guarantee
	defer tick.Stop()
	for {
		for ctx.Err() == nil {
			evs, err := st.Events.ListAfterSeq(ctx, cursor, 200)
			if err != nil {
				e.cfg.Log.Warn("workflow events: read", "err", err)
				break
			}
			done := false
			for _, ev := range evs {
				if err := e.onEvent(ctx, ev); err != nil {
					e.cfg.Log.Warn("workflow events: start", "event", ev.ID, "err", err)
					done = true
					break // retried from this event at the next tick
				}
				cursor = ev.Seq
			}
			if done || len(evs) < 200 {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-kick:
		case <-tick.C:
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// onEvent starts the team's event workflows that match ev.
func (e *Engine) onEvent(ctx context.Context, ev db.Event) error {
	if ev.Trigger != nil && ev.Trigger.Depth >= maxEventDepth {
		return nil
	}
	wfs, err := e.cfg.Store.Workflows.ListEnabled(ctx, TriggerEvent, ev.TeamID)
	if err != nil {
		return err
	}
	body := map[string]any{"id": ev.ID, "type": ev.Type, "occurredAt": ev.OccurredAt.UTC().Format(time.RFC3339),
		"teamId": ev.TeamID, "projectId": ev.ProjectID, "environmentId": ev.EnvironmentID, "actor": ev.Actor, "data": ev.Data}
	b, _ := json.Marshal(body)
	_ = json.Unmarshal(b, &body)
	for _, wf := range wfs {
		def, err := FromColumns(wf.Graph, wf.Trigger)
		if err != nil || !matchEvent(def.Trigger.Events, ev.Type) ||
			(def.Trigger.ProjectID != "" && (ev.ProjectID == nil || *ev.ProjectID != def.Trigger.ProjectID)) {
			continue
		}
		if _, err := e.Start(ctx, wf, TriggerEvent, map[string]any{"body": body}, "event:"+ev.ID); err != nil && !errors.Is(err, ErrDuplicate) {
			return err
		}
	}
	return nil
}
