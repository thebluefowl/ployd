// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"net/http"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

// audit appends to the audit log. A failure is logged, not returned: the
// audit log records actions, it does not gate them (inside a transaction
// pass that transaction's Repos and check the error yourself instead).
func (s *Server) audit(ctx context.Context, r *db.Repos, c *Caller, teamID, action, targetType, targetID string, details map[string]any) {
	if err := s.auditTx(ctx, r, c, teamID, action, targetType, targetID, details); err != nil {
		s.log.Error("audit append failed", "action", action, "err", err)
	}
}

func (s *Server) auditTx(ctx context.Context, r *db.Repos, c *Caller, teamID, action, targetType, targetID string, details map[string]any) error {
	a := db.AuditEvent{Action: action, TargetType: targetType, TargetID: targetID, Details: details, ActorType: "system"}
	if c != nil {
		switch {
		case c.Workflow != "":
			a.ActorType, a.ActorID = "workflow", &c.Workflow
		case c.Token != nil:
			a.ActorType, a.ActorID = "token", &c.Token.ID
		case c.PlatformAdmin && (teamID == "" || !c.isMember(teamID)):
			a.ActorType, a.ActorID = "platform_admin", &c.User.ID
		default:
			a.ActorType, a.ActorID = "user", &c.User.ID
		}
	}
	if teamID != "" {
		a.TeamID = &teamID
	}
	_, err := r.Audit.Append(ctx, a)
	return err
}

func (c *Caller) isMember(teamID string) bool {
	_, ok := c.Memberships[teamID]
	return ok
}

// ListEvents implements GET /events: the events of the team or project
// asked for, or of every team the caller can read.
func (s *Server) ListEvents(w http.ResponseWriter, r *http.Request, params apiv1.ListEventsParams) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	f := db.EventFilter{Type: deref(params.Type)}
	switch {
	case t.Project != nil:
		f.ProjectIDs, f.ProjectID = []string{t.Project.ID}, t.Project.ID
	case t.Team != nil:
		f.TeamIDs, f.ProjectIDs = s.visibleIn(c, t.Team.ID)
	default:
		teams, projects, err := s.readable(ctx, c)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		f.TeamIDs, f.ProjectIDs = teams, projects
	}
	items, next, err := s.store.Events.List(ctx, f, page(params.Cursor, params.Limit))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.Event, len(items))
	for i, e := range items {
		out[i] = eventToAPI(e)
	}
	writeJSON(w, http.StatusOK, struct {
		Items      []apiv1.Event `json:"items"`
		NextCursor *string       `json:"nextCursor,omitempty"`
	}{out, optString(next)})
}

// visibleIn is what c can read in teamID: the whole team, or only the
// projects a limited membership names.
func (s *Server) visibleIn(c *Caller, teamID string) (teams, projects []string) {
	if m, ok := c.Memberships[teamID]; ok && !c.PlatformAdmin && len(m.ProjectIDs) > 0 {
		return nil, m.ProjectIDs
	}
	return []string{teamID}, nil
}

// readable lists the teams and projects c can read events of (every team
// for a platform admin).
func (s *Server) readable(ctx context.Context, c *Caller) (teams, projects []string, err error) {
	if c.PlatformAdmin {
		p := db.Page{Limit: 200}
		for {
			ts, next, err := s.store.Teams.List(ctx, p)
			if err != nil {
				return nil, nil, err
			}
			for _, t := range ts {
				teams = append(teams, t.ID)
			}
			if next == "" {
				return teams, nil, nil
			}
			p.After = next
		}
	}
	for id := range c.Memberships {
		if !c.member(viewPerm, id, "") {
			continue
		}
		ts, ps := s.visibleIn(c, id)
		teams, projects = append(teams, ts...), append(projects, ps...)
	}
	return teams, projects, nil
}

func page(cursor *string, limit *int) db.Page {
	p := db.Page{After: deref(cursor)}
	if limit != nil {
		p.Limit = *limit
	}
	return p
}

func eventToAPI(e db.Event) apiv1.Event {
	out := apiv1.Event{Id: e.ID, Type: e.Type, OccurredAt: e.OccurredAt.UTC(), TeamId: e.TeamID,
		ProjectId: e.ProjectID, EnvironmentId: e.EnvironmentID, Data: e.Data}
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	out.Actor.Type = apiv1.EventActorType(e.Actor.Type)
	out.Actor.Id = optString(e.Actor.ID)
	out.Actor.Name = optString(e.Actor.Name)
	return out
}
