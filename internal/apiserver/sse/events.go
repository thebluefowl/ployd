// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package sse

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

// eventBatch bounds one catch-up query.
const eventBatch = 500

// eventJSON is an event as contracts/events.schema.json (and the OpenAPI
// Event schema) writes it.
type eventJSON struct {
	ID            string           `json:"id"`
	Type          string           `json:"type"`
	OccurredAt    time.Time        `json:"occurredAt"`
	TeamID        string           `json:"teamId"`
	ProjectID     *string          `json:"projectId,omitempty"`
	EnvironmentID *string          `json:"environmentId,omitempty"`
	Actor         db.EventActor    `json:"actor"`
	Trigger       *db.EventTrigger `json:"trigger,omitempty"`
	Data          map[string]any   `json:"data"`
}

func toJSON(e db.Event) eventJSON {
	d := e.Data
	if d == nil {
		d = map[string]any{}
	}
	return eventJSON{ID: e.ID, Type: e.Type, OccurredAt: e.OccurredAt.UTC(), TeamID: e.TeamID, ProjectID: e.ProjectID,
		EnvironmentID: e.EnvironmentID, Actor: e.Actor, Trigger: e.Trigger, Data: d}
}

// typeMatches applies the `type` filter: an exact type, or a prefix ending
// in "." (e.g. "build.").
func typeMatches(filter, typ string) bool {
	if filter == "" {
		return true
	}
	if strings.HasSuffix(filter, ".") {
		return strings.HasPrefix(typ, filter)
	}
	return filter == typ
}

// StreamEvents serves GET /events/stream: every event the caller may view
// (team permission `view`, limited to the projects of a scoped
// membership), filtered by team, project and type. Each SSE event's name
// is the event type, its id the event id and its data the Event. With
// Last-Event-ID the stream first replays what came after that event;
// without it, it starts with the next event.
func (h *Handler) StreamEvents(w http.ResponseWriter, r *http.Request, params apiv1.StreamEventsParams) {
	grants, err := h.cfg.Caller(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in first")
		return
	}
	var teams []string
	for _, g := range grants {
		if params.Team != nil && *params.Team != g.TeamID {
			continue
		}
		if canView([]Grant{g}, g.TeamID, "") {
			teams = append(teams, g.TeamID)
		}
	}
	if params.Team != nil && len(teams) == 0 {
		writeError(w, http.StatusForbidden, "forbidden", "you cannot view this team")
		return
	}
	project, typ := deref(params.Project), deref(params.Type)
	ctx := r.Context()

	wake, unsubscribe := h.hub.subscribe() // before reading the start point, so nothing falls in between
	defer unsubscribe()

	after, err := h.startSeq(ctx, params.LastEventID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not read events")
		h.log.Error("events stream start", "err", err)
		return
	}
	st := startStream(w)
	if len(teams) == 0 {
		// Nothing visible yet; keep the stream open (memberships are read
		// at connect time, so a reconnect picks up new ones).
		teams = []string{}
	}
	beat := time.NewTicker(h.cfg.Heartbeat)
	defer beat.Stop()
	poll := time.NewTicker(h.cfg.Poll)
	defer poll.Stop()
	// seq is assigned at INSERT but rows become visible at COMMIT, so a row
	// with a lower seq can appear after a higher one was read. after only
	// advances past events older than the settle window; younger ones are
	// re-read on each pass and sent once (seen).
	seen := map[int64]struct{}{}
	for {
		for {
			evs, err := h.eventsAfter(ctx, after, teams, project)
			if err != nil {
				if ctx.Err() == nil {
					h.log.Warn("events stream query", "err", err)
					_ = st.retry(2 * time.Second)
				}
				return
			}
			cutoff := time.Now().Add(-h.cfg.Settle)
			advanced, stable := false, true
			for _, e := range evs {
				if _, dup := seen[e.Seq]; !dup {
					pid := ""
					if e.ProjectID != nil {
						pid = *e.ProjectID
					}
					if canView(grants, e.TeamID, pid) && typeMatches(typ, e.Type) {
						if err := st.event(e.ID, e.Type, toJSON(e)); err != nil {
							return
						}
					}
					seen[e.Seq] = struct{}{}
				}
				if stable && e.OccurredAt.Before(cutoff) {
					after, advanced = e.Seq, true
					delete(seen, e.Seq)
				} else {
					stable = false
				}
			}
			if len(evs) < eventBatch || !advanced {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-poll.C:
		case <-beat.C:
			if err := st.comment("ping"); err != nil {
				return
			}
		}
	}
}

// startSeq is the seq to stream after: that of Last-Event-ID when it names
// a known event, else the newest event now.
func (h *Handler) startSeq(ctx context.Context, last *string) (int64, error) {
	if id := deref(last); id != "" {
		var seq int64
		err := h.cfg.Store.Pool.QueryRow(ctx, `SELECT seq FROM events WHERE id = $1`, id).Scan(&seq)
		if err == nil {
			return seq, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return 0, err
		}
		// Unknown (pruned) id: ids are time-ordered ULIDs, so resume from
		// the first event with a larger id instead of skipping to the end.
		if strings.HasPrefix(id, db.PrefixEvent+"_") {
			err := h.cfg.Store.Pool.QueryRow(ctx, `SELECT min(seq) - 1 FROM events WHERE id > $1`, id).Scan(&seq)
			if err == nil && seq > 0 {
				return seq, nil
			}
		}
	}
	var seq int64
	err := h.cfg.Store.Pool.QueryRow(ctx, `SELECT COALESCE(max(seq), 0) FROM events`).Scan(&seq)
	return seq, err
}

func (h *Handler) eventsAfter(ctx context.Context, after int64, teams []string, project string) ([]db.Event, error) {
	rows, err := h.cfg.Store.Pool.Query(ctx, `SELECT seq, id, type, occurred_at, team_id, project_id, environment_id,
		actor, trigger, data FROM events
		WHERE seq > $1 AND team_id = ANY($2) AND ($3 = '' OR project_id = $3)
		ORDER BY seq LIMIT $4`, after, teams, project, eventBatch)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[db.Event])
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
