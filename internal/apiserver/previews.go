// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/previews"
)

// Share links last a week unless asked otherwise (openapi createShareLink).
const (
	defaultShareSeconds = 604800
	minShareSeconds     = 300
	maxShareSeconds     = 2592000
	// accessTTL is how long a signed-in member's preview cookie lasts.
	accessTTL = 12 * time.Hour
)

// PreviewSettings returns the install's preview cap settings
// (PloydConfig: maxPreviews, previewIdleMinutes, previewWhenFull).
func (s *Server) PreviewSettings(ctx context.Context) previews.Settings {
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		s.log.Warn("install config unreadable; default preview settings", "err", err)
		return previews.DefaultSettings()
	}
	return SettingsOf(info)
}

// SettingsOf turns the install config into preview settings.
func SettingsOf(info InstallInfo) previews.Settings {
	set := previews.Settings{Max: info.MaxPreviews, IdleMinutes: info.PreviewIdleMinutes, WhenFull: info.PreviewWhenFull}
	if set.IdleMinutes == 0 {
		set.IdleMinutes = previews.DefaultIdleMinutes
	}
	return set
}

// previewDomain is where previews live: the preview domain, or the main
// domain when the install has no separate one.
func (s *Server) previewDomain(ctx context.Context) (string, error) {
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		return "", err
	}
	if d := strings.ToLower(info.PreviewDomain); d != "" {
		return d, nil
	}
	return strings.ToLower(info.MainDomain), nil
}

// signer returns the preview token signer: Config.Signer, else the
// install's key from Postgres (loaded once).
func (s *Server) signer(ctx context.Context) (*previews.Signer, error) {
	s.signerMu.Lock()
	defer s.signerMu.Unlock()
	if s.cfg.Signer != nil {
		return s.cfg.Signer, nil
	}
	sg, err := previews.LoadSigner(ctx, s.store)
	if err != nil {
		return nil, err
	}
	s.cfg.Signer = sg
	return sg, nil
}

// ApproveBuild implements POST /builds/{build}/approve: a fork build
// waiting for approval is queued. It still gets no project secrets (the
// build scheduler and the operator withhold them from fork builds).
func (s *Server) ApproveBuild(w http.ResponseWriter, r *http.Request, _ apiv1.BuildId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	if t.Build.Status != "awaiting_approval" {
		s.fail(w, r, errConflict("conflict", "build "+t.Build.ID+" is "+t.Build.Status+", not awaiting approval"))
		return
	}
	var b db.Build
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if _, err := rp.Builds.Approve(ctx, t.Build.ID, c.ActorID(), s.now()); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return errConflict("conflict", "build "+t.Build.ID+" is not awaiting approval")
			}
			return err
		}
		var err error
		if b, err = rp.Builds.Get(ctx, t.Build.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "build.approve", "build", b.ID,
			map[string]any{"pullRequest": b.PRNumber, "commitSha": b.CommitSHA})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, buildToAPI(b))
}

// DeleteEnvironment implements DELETE /environments/{environment}: a
// preview only.
func (s *Server) DeleteEnvironment(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	if t.Env.Kind == "production" {
		s.fail(w, r, errConflict("production_environment", "the production environment cannot be deleted"))
		return
	}
	set := s.PreviewSettings(ctx)
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		done, err := previews.Delete(ctx, rp.DB(), t.Env.ID, "manual", c.Actor(), set)
		if err != nil || !done {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "environment.delete", "environment", t.Env.ID,
			map[string]any{"hostname": t.Env.Hostname})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// WakeEnvironment implements POST /environments/{environment}/wake, under
// the preview cap (the same decision as the edge's Wake).
func (s *Server) WakeEnvironment(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	if t.Env.Kind != "preview" {
		s.fail(w, r, errConflict("conflict", "only previews sleep"))
		return
	}
	res, err := previews.Wake(ctx, s.store, t.Env.ID, s.PreviewSettings(ctx))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if res.Outcome == previews.Failed {
		s.fail(w, r, errConflict("conflict", res.Message))
		return
	}
	// A wake can put another preview to sleep (sleep_lru): record who asked.
	s.audit(ctx, s.store.Repos, c, t.Project.TeamID, "environment.wake", "environment", t.Env.ID,
		map[string]any{"hostname": t.Env.Hostname, "outcome": string(res.Outcome), "evicted": res.Evicted})
	e, err := s.store.Environments.Get(ctx, t.Env.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.envToAPI(ctx, e))
}

// DatabaseWarnBytes is the SQLite size above which an environment's database
// carries a warning (250 MB).
const DatabaseWarnBytes = 250 << 20

// RestoreDatabase implements POST /environments/{environment}/database/restore:
// the operator restores the environment's SQLite database to the timestamp.
func (s *Server) RestoreDatabase(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.RestoreDatabaseJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.Timestamp.After(time.Now()) {
		s.fail(w, r, errBadRequest("timestamp is in the future"))
		return
	}
	if t.Project.Database == nil || t.Env.State == "deleted" {
		s.fail(w, r, errConflict("conflict", "the environment has no SQLite database"))
		return
	}
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Environments.RequestDBRestore(ctx, t.Env.ID, in.Timestamp.UTC()); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "environment", t.Env.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "environment.database.restore", "environment", t.Env.ID,
			map[string]any{"timestamp": in.Timestamp.UTC().Format(time.RFC3339)})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	e, err := s.store.Environments.Get(ctx, t.Env.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.envToAPI(ctx, e))
}

// CreateShareLink implements POST /environments/{environment}/share-links:
// a signed token for the hostname with an expiry, recorded in share_links.
func (s *Server) CreateShareLink(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.CreateShareLinkJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	secs := defaultShareSeconds
	if in.ExpiresInSeconds != nil {
		secs = *in.ExpiresInSeconds
	}
	if secs < minShareSeconds || secs > maxShareSeconds {
		s.fail(w, r, errBadRequest("expiresInSeconds must be between 300 and 2592000"))
		return
	}
	if t.Env.State == "deleted" {
		s.fail(w, r, errConflict("conflict", "the environment is deleted"))
		return
	}
	sg, err := s.signer(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	exp := s.now().Add(time.Duration(secs) * time.Second).UTC().Truncate(time.Second)
	var link db.ShareLink
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		var by *string
		if c.User.ID != "" {
			by = &c.User.ID
		}
		if link, err = rp.ShareLinks.Create(ctx, db.ShareLink{EnvironmentID: t.Env.ID, CreatedBy: by, ExpiresAt: exp}); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "share_link.create", "environment", t.Env.ID,
			map[string]any{"shareLink": link.ID, "expiresAt": exp.Format(time.RFC3339)})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	tok := sg.Token(t.Env.Hostname, t.Project.TeamID, exp)
	writeJSON(w, http.StatusCreated, map[string]any{"id": link.ID, "url": authLink(t.Env.Hostname, tok, "/"),
		"expiresAt": exp})
}

// authLink is the edge's /__ployd/auth address that sets the access
// cookie for hostname and goes to ret.
func authLink(hostname, token, ret string) string {
	return urlOf(hostname) + "/__ployd/auth?token=" + url.QueryEscape(token) + "&return=" + url.QueryEscape(ret)
}

// EdgeAuthPath is where the edge sends a visitor of a protected preview
// (EdgeSettings.auth_url).
const EdgeAuthPath = BasePath + "/edge/auth"

// edgeAuth serves GET /api/v1/edge/auth?host=..&return=..: a signed-in
// person who may view the project is sent back to the preview with an
// access token; anyone else signs in first. Previews are only ever given
// a token for their own hostname, and only to team members (view on the
// project).
func (s *Server) edgeAuth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	host := strings.ToLower(r.URL.Query().Get("host"))
	ret := r.URL.Query().Get("return")
	if ret == "" || !strings.HasPrefix(ret, "/") || strings.HasPrefix(ret, "//") || strings.ContainsAny(ret, "\\\r\n") {
		ret = "/"
	}
	c, err := s.authenticate(r)
	if errors.Is(err, errUnauthenticated) {
		back := EdgeAuthPath + "?host=" + url.QueryEscape(host) + "&return=" + url.QueryEscape(ret)
		http.Redirect(w, r, BasePath+"/auth/github/login?redirect_to="+url.QueryEscape(back), http.StatusFound)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var envID, projectID, teamID string
	err = s.store.Pool.QueryRow(ctx, `SELECT e.id, p.id, p.team_id FROM environments e JOIN projects p ON p.id = e.project_id
		WHERE e.state <> 'deleted' AND (e.hostname = $1 OR e.id IN (SELECT environment_id FROM domains WHERE hostname = $1))
		LIMIT 1`, host).Scan(&envID, &projectID, &teamID)
	if err != nil || !c.Allowed(authz.View, teamID, projectID) {
		writeError(w, http.StatusForbidden, "forbidden", "you do not have access to "+host)
		return
	}
	sg, err := s.signer(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	tok := sg.Token(host, teamID, s.now().Add(accessTTL))
	w.Header().Set("Cache-Control", "no-store")
	//nolint:gosec // host is a known environment's hostname, checked above
	http.Redirect(w, r, authLink(host, tok, ret), http.StatusFound)
}

// PromoteRelease implements POST /releases/{release}/promote: a preview
// release goes to production. The artifact (image or manifest) is reused
// unless a build-time value differs between the preview's scope and
// production (then the commit is rebuilt with production values and the
// rebuild's release is the promoted one, 202).
func (s *Server) PromoteRelease(w http.ResponseWriter, r *http.Request, _ apiv1.ReleaseId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	if t.Env.Kind != "preview" {
		s.fail(w, r, errConflict("conflict", "only a preview's release can be promoted"))
		return
	}
	from := *t.Release
	if from.BuildID == nil {
		s.fail(w, r, errConflict("conflict", "release "+from.ID+" has no build to promote"))
		return
	}
	b, err := s.store.Builds.Get(ctx, *from.BuildID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	differs := b.FromFork // a fork build had no project values at all
	if !differs {
		vars, err := s.store.EnvVars.ListWithValues(ctx, t.Project.ID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		branch := ""
		if t.Env.RefBranch != nil {
			branch = *t.Env.RefBranch
		}
		differs = !sameMaps(buildValues(vars, *t.Project, false, branch), buildValues(vars, *t.Project, true, ""))
	}
	var rel db.Release
	var rebuild db.Build
	err = s.store.WithTx(ctx, func(rp *db.Repos) error {
		prod, err := rp.Environments.GetProduction(ctx, t.Project.ID)
		if errors.Is(err, db.ErrNotFound) {
			return errConflict("conflict", "the project has no production environment")
		}
		if err != nil {
			return err
		}
		if differs {
			if rebuild, err = rp.Builds.Create(ctx, db.Build{ProjectID: t.Project.ID, CommitSHA: b.CommitSHA,
				CommitMessage: b.CommitMessage, Branch: t.Project.ProductionBranch, Trigger: "promote",
				TriggeredBy: optString(c.ActorID())}); err != nil {
				return err
			}
			if _, err := rp.DB().Exec(ctx, `UPDATE builds SET promoted_from = $2 WHERE id = $1`, rebuild.ID, from.ID); err != nil {
				return err
			}
			return s.auditTx(ctx, rp, c, t.Project.TeamID, "release.promote", "release", from.ID,
				map[string]any{"rebuilt": true, "build": rebuild.ID})
		}
		origin := from.ManifestReleaseID()
		var snap *string
		if cur := prod.CurrentReleaseID; cur != nil {
			if pr, err := rp.Releases.Get(ctx, *cur); err == nil {
				snap = pr.EnvSnapshotHash
			}
		}
		if rel, err = rp.Releases.Create(ctx, db.Release{EnvironmentID: prod.ID, BuildID: from.BuildID, Source: "promote",
			RolledBackFrom: &origin, Workload: from.Workload, ResolvedConfig: from.ResolvedConfig,
			ImageRef: from.ImageRef, Port: from.Port, HealthPath: from.HealthPath,
			StaticManifestKey: from.StaticManifestKey, RouteTimeoutSeconds: from.RouteTimeoutSeconds,
			Framework: from.Framework, EnvSnapshotHash: snap, CreatedBy: optString(c.ActorID())}); err != nil {
			return err
		}
		if err := rp.Environments.SetCurrentRelease(ctx, prod.ID, rel.ID); err != nil {
			return err
		}
		for _, o := range [][2]string{{"release", rel.ID}, {"environment", prod.ID}} {
			if _, err := rp.Outbox.Enqueue(ctx, o[0], o[1]); err != nil {
				return err
			}
		}
		if _, err := rp.Events.Insert(ctx, db.Event{Type: "release.promoted", TeamID: t.Project.TeamID,
			ProjectID: &t.Project.ID, EnvironmentID: &prod.ID, Actor: c.Actor(),
			Data: map[string]any{"releaseId": rel.ID, "fromReleaseId": from.ID, "rebuilt": false}}); err != nil {
			return err
		}
		t.Env = &prod
		return s.auditTx(ctx, rp, c, t.Project.TeamID, "release.promote", "release", from.ID,
			map[string]any{"rebuilt": false, "release": rel.ID})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if differs {
		writeJSON(w, http.StatusAccepted, buildToAPI(rebuild))
		return
	}
	e, err := s.store.Environments.Get(ctx, rel.EnvironmentID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, releaseToAPI(rel, e, b.CommitSHA))
}

// buildValues are the values baked in at build time for an environment:
// build kind, plus runtime_public when the project inlines it into the
// build (UC3). Production scope for production; preview scope overridden
// by branch:<branch> otherwise (as the build scheduler resolves them).
func buildValues(vars []db.EnvVar, p db.Project, production bool, branch string) map[string]string {
	out := map[string]string{}
	scopes := []string{"preview", "branch:" + branch}
	if production {
		scopes = []string{"production"}
	}
	for _, scope := range scopes {
		for _, v := range vars {
			if v.Scope == scope && (v.Kind == "build" || (v.Kind == "runtime_public" && p.RuntimePublicEnv)) {
				out[v.Kind+"\x00"+v.Key] = v.Value
			}
		}
	}
	return out
}

func sameMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// deletePreviewsNotWanted deletes the live previews the project's preview
// mode no longer asks for (after a settings change).
func (s *Server) deletePreviewsNotWanted(ctx context.Context, rp *db.Repos, c *Caller, p db.Project) error {
	envs, err := rp.Environments.ListByProject(ctx, p.ID)
	if err != nil {
		return err
	}
	set := s.PreviewSettings(ctx)
	for _, e := range envs {
		if e.Kind != "preview" || e.State == "deleted" {
			continue
		}
		ref := previews.Ref{PR: e.RefPR}
		if e.RefBranch != nil {
			ref.Branch = *e.RefBranch
		}
		if previews.Wanted(p, ref) {
			continue
		}
		if _, err := previews.Delete(ctx, rp.DB(), e.ID, "manual", c.Actor(), set); err != nil {
			return err
		}
	}
	return nil
}
