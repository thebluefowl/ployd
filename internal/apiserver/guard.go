// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
)

// opInfo is what the guard needs to know about an operation, read from
// the embedded spec.
type opInfo struct {
	ID         string
	Phase      int
	Permission string // x-ployd-permission
	Scope      string // x-ployd-scope: "", "environment" or "env-var"
}

// Special x-ployd-permission values (contracts/README.md).
const (
	permPublic        = "public"
	permAuthenticated = "authenticated"
	permPlatformAdmin = "platform-admin"
	permBreakGlass    = "break-glass"
)

// releasePhase is the highest roadmap phase this release serves.
const releasePhase = 3

// notYet lists operations of a served phase that a work package has not
// implemented yet; they answer 501 until it lands. Each package deletes
// its own entries.
var notYet = map[string]string{}

func loadOps() (map[string]opInfo, error) {
	spec, err := apiv1.GetSpec()
	if err != nil {
		return nil, fmt.Errorf("apiserver: load embedded spec: %w", err)
	}
	ops := map[string]opInfo{}
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			phase, err := extInt(op.Extensions["x-ployd-phase"])
			if err != nil {
				return nil, fmt.Errorf("apiserver: %s x-ployd-phase: %w", op.OperationID, err)
			}
			perm, _ := extString(op.Extensions["x-ployd-permission"])
			scope, _ := extString(op.Extensions["x-ployd-scope"])
			if perm == "" {
				return nil, fmt.Errorf("apiserver: %s has no x-ployd-permission", op.OperationID)
			}
			// The embedded spec carries Go-style ids (CreateBuild); use the
			// contract's (createBuild).
			id := op.OperationID
			if id != "" {
				id = strings.ToLower(id[:1]) + id[1:]
			}
			ops[method+" "+BasePath+path] = opInfo{ID: id, Phase: phase, Permission: perm, Scope: scope}
		}
	}
	return ops, nil
}

func extInt(v any) (int, error) {
	switch x := v.(type) {
	case float64:
		return int(x), nil
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case json.Number:
		i, err := x.Int64()
		return int(i), err
	case json.RawMessage:
		return strconv.Atoi(strings.TrimSpace(string(x)))
	case string:
		return strconv.Atoi(x)
	}
	return 0, fmt.Errorf("unexpected %T", v)
}

func extString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.RawMessage:
		var s string
		return s, json.Unmarshal(x, &s) == nil
	}
	return "", false
}

// guardedMux is the BaseRouter given to the generated handler: every
// operation it registers is wrapped in the guard for that operation.
type guardedMux struct {
	mux *http.ServeMux
	s   *Server
}

func (g *guardedMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	op, ok := g.s.ops[pattern]
	if !ok {
		// Every generated route is in the spec; refuse to serve one the
		// guard does not know rather than serve it unguarded.
		panic("apiserver: no operation for route " + pattern)
	}
	g.mux.HandleFunc(pattern, g.s.guard(op, h))
}

func (g *guardedMux) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.mux.ServeHTTP(w, r) }

// Target is what an operation acts on, resolved by the guard from the
// path (and query or body) before the handler runs.
type Target struct {
	Team    *db.Team
	Project *db.Project
	Env     *db.Environment
	Build   *db.Build
	Release *db.Release
	EnvVar  *db.EnvVar
	Job     *db.Job
	JobRun  *db.JobRun
	Domain  *db.Domain
	// Workflow and WorkflowRun: workflows (WP-25 a); a run's workflow is Workflow.
	Workflow    *db.Workflow
	WorkflowRun *db.WorkflowRun
	// AlertRule and Channel: alerts (WP-20 b).
	AlertRule *db.AlertRule
	Channel   *db.NotificationChannel
	// DBConnection and DBLink: external databases (WP-23).
	DBConnection *db.DBConnection
	DBLink       *db.ProjectDBLink
	// EnvKind is the environment kind an env-dependent permission was
	// resolved for ("production" or "preview", or an env var scope).
	EnvKind string
}

type targetKey struct{}

func targetFrom(r *http.Request) *Target {
	t, _ := r.Context().Value(targetKey{}).(*Target)
	if t == nil {
		return &Target{}
	}
	return t
}

// guard enforces the operation's phase and x-ployd-permission.
func (s *Server) guard(op opInfo, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if op.Phase > releasePhase {
			writeError(w, http.StatusNotImplemented, "not_implemented",
				fmt.Sprintf("%s is a Phase %d operation, not available in this release", op.ID, op.Phase))
			return
		}
		if wp, ok := notYet[op.ID]; ok {
			notImplemented(w, op.ID+" ("+wp+")")
			return
		}
		if op.Permission == permPublic {
			next(w, r)
			return
		}
		c, err := s.authenticate(r)
		if err != nil {
			if errors.Is(err, errUnauthenticated) {
				writeError(w, http.StatusUnauthorized, "unauthorized", "sign in or send an API token")
				return
			}
			s.fail(w, r, err)
			return
		}
		ctx := WithCaller(r.Context(), c)
		r = r.WithContext(ctx)
		switch op.Permission {
		case permAuthenticated:
			next(w, r)
			return
		case permPlatformAdmin:
			if !c.PlatformAdmin {
				writeError(w, http.StatusForbidden, "forbidden", "platform admins only")
				return
			}
			next(w, r)
			return
		}
		t, err := s.resolve(ctx, op, r)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		perm := authz.Permission(op.Permission)
		if op.Permission == permBreakGlass {
			// Reading a secret value is not a permission (WP-18e): the
			// break-glass action is open to platform admins and to members
			// who may change the variable anyway (secrets:<its scope> on its
			// project); the handler demands a reason, audits and notifies.
			if t.EnvVar == nil {
				s.fail(w, r, fmt.Errorf("apiserver: break-glass operation %s has no env var target", op.ID))
				return
			}
			p, err := authz.ForEnvironment(authz.ActionSecrets, t.EnvVar.Scope)
			if err != nil {
				s.fail(w, r, errBadRequest(err.Error()))
				return
			}
			perm = p
		} else if family, ok := strings.CutSuffix(op.Permission, ":{env}"); ok {
			p, err := authz.ForEnvironment(authz.Action(family), t.EnvKind)
			if err != nil {
				s.fail(w, r, errBadRequest(err.Error()))
				return
			}
			perm = p
		}
		if t.Team == nil {
			// Not tied to one team (the GitHub App's installations, an
			// unfiltered event list): the permission in any team will do;
			// the handler narrows what it returns.
			if !c.AllowedAnyTeam(perm) {
				writeError(w, http.StatusForbidden, "forbidden", "missing permission "+string(perm))
				return
			}
		} else {
			projectID := ""
			if t.Project != nil {
				projectID = t.Project.ID
			}
			if m, member := c.Memberships[t.Team.ID]; member && !c.PlatformAdmin && projectID != "" &&
				len(m.ProjectIDs) > 0 && !slices.Contains(m.ProjectIDs, projectID) {
				// A member limited to some of the team's projects knows the
				// team: another project of it is forbidden, not hidden.
				writeError(w, http.StatusForbidden, "forbidden", "your membership is limited to other projects of this team")
				return
			}
			if !c.Allowed(authz.View, t.Team.ID, projectID) {
				// Do not reveal that the object exists.
				writeError(w, http.StatusNotFound, "not_found", "not found")
				return
			}
			if !c.Allowed(perm, t.Team.ID, projectID) {
				writeError(w, http.StatusForbidden, "forbidden", "missing permission "+string(perm))
				return
			}
			if r.Method != http.MethodGet && !c.member(perm, t.Team.ID, projectID) {
				// A platform admin acting in a team through implicit access.
				s.audit(ctx, s.store.Repos, c, t.Team.ID, "platform_admin.access", "operation", op.ID,
					map[string]any{"permission": string(perm), "path": r.URL.Path})
			}
		}
		next(w, r.WithContext(context.WithValue(ctx, targetKey{}, t)))
	}
}

// checkCSRF protects cookie-authenticated unsafe requests: a browser's
// Origin must be the API's own (PublicURL, else the request host), or
// Sec-Fetch-Site must say same-origin, and a body must be declared JSON
// (so a cross-site text/plain form or no-cors fetch cannot reach a
// handler). Bearer-token requests carry no ambient credential and are exempt;
// requests with neither header are not from a browser.
func (s *Server) checkCSRF(r *http.Request) error {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return nil
	}
	if r.Header.Get("Authorization") != "" {
		return nil
	}
	if o := r.Header.Get("Origin"); o != "" {
		own := r.Host
		if s.cfg.PublicURL != "" {
			if u, err := url.Parse(s.cfg.PublicURL); err == nil && u.Host != "" {
				own = u.Host
			}
		}
		if u, err := url.Parse(o); err != nil || !strings.EqualFold(u.Host, own) {
			return errForbidden("cross-origin request refused")
		}
	} else if f := r.Header.Get("Sec-Fetch-Site"); f != "" && f != "same-origin" && f != "none" {
		return errForbidden("cross-origin request refused")
	}
	if r.ContentLength != 0 {
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			return &apiError{http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json"}
		}
	}
	return nil
}

// resolve loads the operation's target and the environment kind an
// env-dependent permission is checked on. A missing object is not_found.
func (s *Server) resolve(ctx context.Context, op opInfo, r *http.Request) (*Target, error) {
	t := &Target{}
	st := s.store
	var err error
	setProject := func(id string) error {
		p, err := st.Projects.Get(ctx, id)
		if err != nil {
			return notFound(err)
		}
		t.Project = &p
		tm, err := st.Teams.Get(ctx, p.TeamID)
		if err != nil {
			return err
		}
		t.Team = &tm
		return nil
	}
	setTeam := func(id string) error {
		tm, err := st.Teams.Get(ctx, id)
		if err != nil {
			return err
		}
		t.Team = &tm
		return nil
	}
	switch {
	case r.PathValue("team") != "":
		tm, err := st.Teams.Get(ctx, r.PathValue("team"))
		if err != nil {
			return nil, notFound(err)
		}
		t.Team = &tm
	case r.PathValue("project") != "":
		if err := setProject(r.PathValue("project")); err != nil {
			return nil, err
		}
	case r.PathValue("envVar") != "":
		v, err := st.EnvVars.Get(ctx, r.PathValue("envVar"))
		if err != nil {
			return nil, notFound(err)
		}
		t.EnvVar = &v
		if err := setProject(v.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("build") != "":
		b, err := st.Builds.Get(ctx, r.PathValue("build"))
		if err != nil {
			return nil, notFound(err)
		}
		t.Build = &b
		if err := setProject(b.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("release") != "":
		rel, err := st.Releases.Get(ctx, r.PathValue("release"))
		if err != nil {
			return nil, notFound(err)
		}
		t.Release = &rel
		if t.Env, err = s.envOf(ctx, rel.EnvironmentID); err != nil {
			return nil, err
		}
		if err := setProject(t.Env.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("job") != "":
		j, err := st.Jobs.Get(ctx, r.PathValue("job"))
		if err != nil {
			return nil, notFound(err)
		}
		t.Job = &j
		if err := setProject(j.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("run") != "":
		run, err := st.JobRuns.Get(ctx, r.PathValue("run"))
		if err != nil {
			return nil, notFound(err)
		}
		t.JobRun = &run
		j, err := st.Jobs.Get(ctx, run.JobID)
		if err != nil {
			return nil, notFound(err)
		}
		t.Job = &j
		if err := setProject(j.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("workflow") != "":
		wf, err := st.Workflows.Get(ctx, r.PathValue("workflow"))
		if err != nil {
			return nil, notFound(err)
		}
		t.Workflow = &wf
		if err := setTeam(wf.TeamID); err != nil {
			return nil, err
		}
	case r.PathValue("workflowRun") != "":
		run, err := st.Workflows.GetRun(ctx, r.PathValue("workflowRun"))
		if err != nil {
			return nil, notFound(err)
		}
		t.WorkflowRun = &run
		wf, err := st.Workflows.Get(ctx, run.WorkflowID)
		if err != nil {
			return nil, notFound(err)
		}
		t.Workflow = &wf
		if err := setTeam(wf.TeamID); err != nil {
			return nil, err
		}
	case r.PathValue("domain") != "":
		d, err := st.Domains.Get(ctx, r.PathValue("domain"))
		if err != nil {
			return nil, notFound(err)
		}
		t.Domain = &d
		if err := setProject(d.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("alertRule") != "":
		a, err := st.Alerts.GetRule(ctx, r.PathValue("alertRule"))
		if err != nil {
			return nil, notFound(err)
		}
		t.AlertRule = &a
		if a.ProjectID == nil || a.EnvironmentID == nil {
			return nil, errNotFound("not found")
		}
		if t.Env, err = s.envOf(ctx, *a.EnvironmentID); err != nil {
			return nil, err
		}
		if err := setProject(*a.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("channel") != "":
		ch, err := st.Alerts.GetChannelMeta(ctx, r.PathValue("channel"))
		if err != nil {
			return nil, notFound(err)
		}
		t.Channel = &ch
		tm, err := st.Teams.Get(ctx, ch.TeamID)
		if err != nil {
			return nil, err
		}
		t.Team = &tm
	case r.PathValue("dbConnection") != "":
		c, err := st.DBConnections.Get(ctx, r.PathValue("dbConnection"))
		if err != nil {
			return nil, notFound(err)
		}
		t.DBConnection = &c
		tm, err := st.Teams.Get(ctx, c.TeamID)
		if err != nil {
			return nil, err
		}
		t.Team = &tm
	case r.PathValue("dbLink") != "":
		l, err := st.DBConnections.GetLink(ctx, r.PathValue("dbLink"))
		if err != nil {
			return nil, notFound(err)
		}
		t.DBLink = &l
		if err := setProject(l.ProjectID); err != nil {
			return nil, err
		}
	case r.PathValue("environment") != "":
		if t.Env, err = s.envOf(ctx, r.PathValue("environment")); err != nil {
			return nil, notFound(err)
		}
		if err := setProject(t.Env.ProjectID); err != nil {
			return nil, err
		}
	default:
		// listEvents / streamEvents narrow by query.
		q := r.URL.Query()
		if p := q.Get("project"); p != "" {
			if err := setProject(p); err != nil {
				return nil, err
			}
		} else if id := q.Get("team"); id != "" {
			tm, err := st.Teams.Get(ctx, id)
			if err != nil {
				return nil, notFound(err)
			}
			t.Team = &tm
		}
	}
	if !strings.HasSuffix(op.Permission, ":{env}") {
		return t, nil
	}
	switch {
	case op.Scope == "env-var" && t.EnvVar != nil:
		t.EnvKind = t.EnvVar.Scope
	case op.Scope == "env-var" && t.DBLink != nil:
		t.EnvKind = t.DBLink.Scope
	case op.Scope == "env-var":
		var body struct {
			Scope string `json:"scope"`
		}
		if err := peekBody(r, &body); err != nil {
			return nil, err
		}
		if body.Scope == "" {
			return nil, errBadRequest("scope is required")
		}
		t.EnvKind = body.Scope
	case t.Env != nil:
		t.EnvKind = t.Env.Kind
	case t.Build != nil:
		t.EnvKind = branchKind(t.Project, t.Build.Branch)
	case op.ID == "createBuild":
		var body struct {
			Branch string `json:"branch"`
		}
		if err := peekBody(r, &body); err != nil {
			return nil, err
		}
		if body.Branch == "" {
			return nil, errBadRequest("branch is required")
		}
		t.EnvKind = branchKind(t.Project, body.Branch)
	default:
		return nil, fmt.Errorf("apiserver: cannot resolve the environment of %s", op.ID)
	}
	return t, nil
}

// branchKind is the environment a build of branch deploys to.
func branchKind(p *db.Project, branch string) string {
	if p != nil && branch == p.ProductionBranch {
		return "production"
	}
	return "preview"
}

func (s *Server) envOf(ctx context.Context, id string) (*db.Environment, error) {
	e, err := s.store.Environments.Get(ctx, id)
	if err != nil {
		return nil, notFound(err)
	}
	return &e, nil
}

func notFound(err error) error {
	if errors.Is(err, db.ErrNotFound) {
		return errNotFound("not found")
	}
	return err
}

// peekBody decodes the JSON body into v and puts the bytes back for the
// handler.
func peekBody(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return errBadRequest("cannot read body")
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(b))
	if err := json.Unmarshal(b, v); err != nil {
		return errBadRequest("invalid JSON body: " + err.Error())
	}
	return nil
}
