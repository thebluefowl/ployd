// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"errors"
	"net/http"
	"slices"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/extdb"
)

// External databases (WP-23). A connection belongs to a team; its URL and
// token are sealed in Postgres and never returned (not even to its
// creator: there is no break-glass read). Saving one asks ployd-operator
// for a reachability test from a pod in the team namespace
// (internal/operator/dbcheck.go). A link puts a connection into one scope
// of a project as a runtime variable; ployd-operator materialises it at
// the environment's next deploy (operator.RuntimeEnvWithLinks).
//
// Connections are team-wide secrets, so changing them needs
// secrets:production; a link is an env var of the project, so it needs
// secrets:<its scope>, like the variable it stands for.

func dbConnectionToAPI(c db.DBConnection, links int) apiv1.DbConnection {
	out := apiv1.DbConnection{Id: c.ID, TeamId: c.TeamID, Name: c.Name, Engine: apiv1.DbEngine(c.Engine),
		TlsMode: apiv1.DbTlsMode(c.TLSMode), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
		HasToken: &c.HasToken, LinkCount: &links}
	out.Check = apiv1.DbCheck{State: apiv1.DbCheckStatePending, CheckedAt: c.LastCheckAt, Message: c.LastCheckNote}
	if c.CheckRequestedAt == nil && c.LastCheckOK != nil {
		out.Check.State = apiv1.DbCheckStateFailed
		if *c.LastCheckOK {
			out.Check.State = apiv1.DbCheckStateOk
		}
	}
	return out
}

// withDescription adds what of the URL may be shown (no password, query
// or token).
func withDescription(out apiv1.DbConnection, rawURL string) apiv1.DbConnection {
	d := extdb.Describe(rawURL)
	out.Host = d.Host
	out.Database, out.Username, out.RedactedUrl = optString(d.Database), optString(d.Username), optString(d.RedactedURL)
	return out
}

func (s *Server) dbConnectionOut(r *http.Request, c db.DBConnection) (apiv1.DbConnection, error) {
	ctx := r.Context()
	full := c
	if full.URL == "" {
		var err error
		if full, err = s.store.DBConnections.GetWithSecrets(ctx, c.ID); err != nil {
			return apiv1.DbConnection{}, err
		}
	}
	counts, err := s.store.DBConnections.LinkCounts(ctx, c.TeamID)
	if err != nil {
		return apiv1.DbConnection{}, err
	}
	return withDescription(dbConnectionToAPI(c, counts[c.ID]), full.URL), nil
}

func checkConnection(name, engine, rawURL, token, tlsMode string) error {
	if !extdb.ValidName(name) {
		return errBadRequest("name: lowercase letters, digits and -, at most 52 characters")
	}
	if err := extdb.Validate(engine, rawURL, token, tlsMode); err != nil {
		return errBadRequest(err.Error())
	}
	return nil
}

func nameTaken(err error, name string) error {
	if errors.Is(err, db.ErrConflict) {
		return errConflict("conflict", "the team already has a connection named "+name)
	}
	return err
}

// ListDbConnections implements GET /teams/{team}/db-connections.
func (s *Server) ListDbConnections(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	ctx := r.Context()
	team := targetFrom(r).Team
	cs, err := s.store.DBConnections.ListByTeam(ctx, team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	counts, err := s.store.DBConnections.LinkCounts(ctx, team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.DbConnection{}
	for _, c := range cs {
		full, err := s.store.DBConnections.GetWithSecrets(ctx, c.ID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out = append(out, withDescription(dbConnectionToAPI(c, counts[c.ID]), full.URL))
	}
	writeJSON(w, http.StatusOK, struct {
		Items []apiv1.DbConnection `json:"items"`
	}{out})
}

// CreateDbConnection implements POST /teams/{team}/db-connections.
func (s *Server) CreateDbConnection(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	var in apiv1.CreateDbConnectionJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	tls := extdb.TLSRequire
	if in.TlsMode != nil {
		tls = string(*in.TlsMode)
	}
	token := ""
	if in.Token != nil {
		token = *in.Token
	}
	if err := checkConnection(in.Name, string(in.Engine), in.Url, token, tls); err != nil {
		s.fail(w, r, err)
		return
	}
	var conn db.DBConnection
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		conn, err = rp.DBConnections.Create(ctx, db.DBConnection{TeamID: team.ID, Name: in.Name, Engine: string(in.Engine),
			TLSMode: tls, URL: in.Url, Token: token, CreatedBy: optString(c.ActorID())}, true)
		if err != nil {
			return nameTaken(err, in.Name)
		}
		return s.auditTx(ctx, rp, c, team.ID, "db_connection.create", "db_connection", conn.ID,
			map[string]any{"name": conn.Name, "engine": conn.Engine, "tlsMode": conn.TLSMode,
				"host": extdb.Describe(in.Url).Host})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out, err := s.dbConnectionOut(r, conn)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// GetDbConnection implements GET /db-connections/{dbConnection}.
func (s *Server) GetDbConnection(w http.ResponseWriter, r *http.Request, _ apiv1.DbConnectionId) {
	out, err := s.dbConnectionOut(r, *targetFrom(r).DBConnection)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// UpdateDbConnection implements PATCH /db-connections/{dbConnection}. A
// new URL, token or TLS mode starts a new test; linked projects get the
// new value at their next deploy.
func (s *Server) UpdateDbConnection(w http.ResponseWriter, r *http.Request, _ apiv1.DbConnectionId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.UpdateDbConnectionJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	var conn db.DBConnection
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		cur, err := rp.DBConnections.GetWithSecrets(ctx, t.DBConnection.ID)
		if err != nil {
			return err
		}
		next := cur
		if in.Name != nil {
			next.Name = *in.Name
		}
		if in.Url != nil {
			next.URL = *in.Url
		}
		if in.Token != nil {
			next.Token = *in.Token
		}
		if in.TlsMode != nil {
			next.TLSMode = string(*in.TlsMode)
		}
		if err := checkConnection(next.Name, next.Engine, next.URL, next.Token, next.TLSMode); err != nil {
			return err
		}
		retest := next.URL != cur.URL || next.Token != cur.Token || next.TLSMode != cur.TLSMode
		if conn, err = rp.DBConnections.Update(ctx, next, retest); err != nil {
			return nameTaken(err, next.Name)
		}
		return s.auditTx(ctx, rp, c, t.Team.ID, "db_connection.update", "db_connection", conn.ID,
			map[string]any{"name": conn.Name, "urlChanged": next.URL != cur.URL, "tokenChanged": next.Token != cur.Token,
				"tlsMode": conn.TLSMode})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out, err := s.dbConnectionOut(r, conn)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteDbConnection implements DELETE /db-connections/{dbConnection}.
func (s *Server) DeleteDbConnection(w http.ResponseWriter, r *http.Request, _ apiv1.DbConnectionId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.DBConnections.Delete(ctx, t.DBConnection.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Team.ID, "db_connection.delete", "db_connection", t.DBConnection.ID,
			map[string]any{"name": t.DBConnection.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// TestDbConnection implements POST /db-connections/{dbConnection}/test.
func (s *Server) TestDbConnection(w http.ResponseWriter, r *http.Request, _ apiv1.DbConnectionId) {
	conn, err := s.store.DBConnections.RequestCheck(r.Context(), targetFrom(r).DBConnection.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out, err := s.dbConnectionOut(r, conn)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, out)
}

func dbLinkToAPI(l db.ProjectDBLink) apiv1.DbLink {
	e := apiv1.DbEngine(l.Engine)
	out := apiv1.DbLink{Id: l.ID, ProjectId: l.ProjectID, DbConnectionId: l.DBConnectionID, EnvVarName: l.EnvVarName,
		Scope: l.Scope, CreatedAt: l.CreatedAt, DbConnectionName: optString(l.ConnectionName), Engine: &e}
	if l.Engine == extdb.RedisREST {
		out.TokenEnvVarName = optString(extdb.TokenEnvVar(l.EnvVarName))
	}
	return out
}

// ListDbLinks implements GET /projects/{project}/db-links.
func (s *Server) ListDbLinks(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ls, err := s.store.DBConnections.LinksByProject(r.Context(), targetFrom(r).Project.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.DbLink{}
	for _, l := range ls {
		out = append(out, dbLinkToAPI(l))
	}
	writeJSON(w, http.StatusOK, struct {
		Items []apiv1.DbLink `json:"items"`
	}{out})
}

// CreateDbLink implements POST /projects/{project}/db-links. Refused when
// a variable it sets is already set in that scope, by another link or by
// an env var (which would hide it).
func (s *Server) CreateDbLink(w http.ResponseWriter, r *http.Request, _ apiv1.ProjectId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	p := *targetFrom(r).Project
	var in apiv1.CreateDbLinkJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := checkScope(in.Scope); err != nil {
		s.fail(w, r, err)
		return
	}
	conn, err := s.store.DBConnections.Get(ctx, in.DbConnectionId)
	if err != nil || conn.TeamID != p.TeamID {
		// Another team's connection is as unknown as a missing one.
		s.fail(w, r, errNotFound("no connection "+in.DbConnectionId+" in this project's team"))
		return
	}
	name := extdb.DefaultEnvVar(conn.Engine)
	if in.EnvVarName != nil && *in.EnvVarName != "" {
		name = *in.EnvVarName
	}
	if !extdb.ValidEnvVarName(name) {
		s.fail(w, r, errBadRequest("invalid envVarName "+name+": letters, digits and _, not starting with a digit or PLOYD_"))
		return
	}
	sets := extdb.VarNames(conn.Engine, name)
	var link db.ProjectDBLink
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		links, err := rp.DBConnections.LinksByProject(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, l := range links {
			if l.Scope != in.Scope {
				continue
			}
			for _, n := range extdb.VarNames(l.Engine, l.EnvVarName) {
				if slices.Contains(sets, n) {
					return errConflict("conflict", n+" is already set in "+in.Scope+" by the link to "+l.ConnectionName)
				}
			}
		}
		vars, err := rp.EnvVars.ListByProject(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, v := range vars {
			if v.Scope == in.Scope && slices.Contains(sets, v.Key) && v.Kind != "build" {
				return errConflict("conflict", "the env var "+v.Key+" is set in "+in.Scope+" and would hide the link; delete it first")
			}
		}
		if link, err = rp.DBConnections.CreateLink(ctx, db.ProjectDBLink{ProjectID: p.ID, DBConnectionID: conn.ID,
			EnvVarName: name, Scope: in.Scope, CreatedBy: optString(c.ActorID())}); err != nil {
			if errors.Is(err, db.ErrConflict) {
				return errConflict("conflict", name+" is already set in "+in.Scope+" by another link")
			}
			return err
		}
		return s.auditTx(ctx, rp, c, p.TeamID, "db_link.create", "project", p.ID,
			map[string]any{"link": link.ID, "connection": conn.Name, "envVarName": name, "scope": in.Scope})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, dbLinkToAPI(link))
}

// DeleteDbLink implements DELETE /db-links/{dbLink}.
func (s *Server) DeleteDbLink(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.DBConnections.DeleteLink(ctx, t.DBLink.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "db_link.delete", "project", t.Project.ID,
			map[string]any{"link": t.DBLink.ID, "connection": t.DBLink.ConnectionName, "envVarName": t.DBLink.EnvVarName,
				"scope": t.DBLink.Scope})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
