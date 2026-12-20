// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"
)

// tokenLifetime matches GitHub's installation access tokens.
const tokenLifetime = time.Hour

func (s *Server) routes() http.Handler {
	m := http.NewServeMux()
	// Authenticated as the app (JWT).
	m.HandleFunc("GET /app", s.app(s.getApp))
	m.HandleFunc("GET /app/installations", s.app(s.listInstallations))
	m.HandleFunc("GET /app/installations/{id}", s.app(s.getInstallation))
	m.HandleFunc("POST /app/installations/{id}/access_tokens", s.app(s.createToken))
	m.HandleFunc("GET /repos/{owner}/{repo}/installation", s.app(s.getRepoInstallation))
	m.HandleFunc("GET /orgs/{org}/installation", s.app(s.getOrgInstallation))
	// Authenticated as an installation (token).
	m.HandleFunc("GET /installation/repositories", s.listInstallationRepos)
	m.HandleFunc("GET /repos/{owner}/{repo}", s.repo(s.getRepo))
	m.HandleFunc("GET /repos/{owner}/{repo}/collaborators/{user}/permission", s.repo(s.getPermission))
	m.HandleFunc("POST /repos/{owner}/{repo}/statuses/{sha}", s.repo(s.createStatus))
	m.HandleFunc("GET /repos/{owner}/{repo}/commits/{ref}/statuses", s.repo(s.listStatuses))
	m.HandleFunc("POST /repos/{owner}/{repo}/check-runs", s.repo(s.createCheckRun))
	m.HandleFunc("PATCH /repos/{owner}/{repo}/check-runs/{id}", s.repo(s.updateCheckRun))
	m.HandleFunc("GET /repos/{owner}/{repo}/check-runs/{id}", s.repo(s.getCheckRun))
	m.HandleFunc("GET /repos/{owner}/{repo}/commits/{ref}/check-runs", s.repo(s.listCheckRuns))
	s.deploymentRoutes(m)
	// Repository content (content.go).
	m.HandleFunc("GET /repos/{owner}/{repo}/tarball", s.repo(s.getTarball))
	m.HandleFunc("GET /repos/{owner}/{repo}/tarball/{ref...}", s.repo(s.getTarball))
	m.HandleFunc("GET /repos/{owner}/{repo}/branches/{branch...}", s.repo(s.getBranch))
	m.HandleFunc("GET /repos/{owner}/{repo}/commits/{ref}", s.repo(s.getCommit))
	m.HandleFunc("GET /__codeload/{token}", s.codeload)
	s.pullRoutes(m)
	// OAuth web flow and the user API (oauth.go).
	m.HandleFunc("GET /login/oauth/authorize", s.authorize)
	m.HandleFunc("POST /login/oauth/access_token", s.accessToken)
	m.HandleFunc("GET /user", s.asUser(s.getUser))
	m.HandleFunc("GET /user/emails", s.asUser(s.getUserEmails))
	m.HandleFunc("GET /user/orgs", s.asUser(s.getUserOrgs))
	m.HandleFunc("GET /user/memberships/orgs/{org}", s.asUser(s.getUserMembership))
	m.HandleFunc("GET /orgs/{org}/members/{user}", s.checkOrgMember)
	m.HandleFunc("GET /user/installations", s.asUser(s.listUserInstallations))
	m.HandleFunc("GET /user/installations/{id}/repositories", s.asUser(s.listUserInstallationRepos))
	if s.control {
		s.controlRoutes(m)
	}
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "Not Found (not implemented by the fake)")
	})
	// go-github's WithEnterpriseURLs puts the REST API under /api/v3/, as
	// GitHub Enterprise Server does; serve both layouts.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v3/"); ok {
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/" + rest
			r2.URL.RawPath = ""
			m.ServeHTTP(w, r2)
			return
		}
		m.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{
		"message":           msg,
		"documentation_url": "https://docs.github.com/rest",
	})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	for _, p := range []string{"Bearer ", "bearer ", "token ", "Token "} {
		if strings.HasPrefix(h, p) {
			return strings.TrimSpace(h[len(p):])
		}
	}
	return ""
}

// app wraps a handler that needs app (JWT) authentication.
func (s *Server) app(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := verifyAppJWT(bearer(r), &s.key.PublicKey, s.appID, s.now()); err != nil {
			writeError(w, http.StatusUnauthorized, "A JSON web token could not be decoded: "+err.Error())
			return
		}
		h(w, r)
	}
}

// repo wraps a handler that needs an installation token covering
// {owner}/{repo}. GitHub answers 404 for a repository the token cannot see.
func (s *Server) repo(h func(http.ResponseWriter, *http.Request, *Repo)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		full := r.PathValue("owner") + "/" + r.PathValue("repo")
		s.mu.Lock()
		tok := bearer(r)
		in, ok := s.tokenInstallation(tok)
		repo := s.repos[full]
		covered := false
		if ok && repo != nil {
			for _, rr := range in.Repos {
				if rr.FullName() == full {
					covered = true
				}
			}
		}
		// A user's OAuth token sees what the user can read (oauth.go).
		if login, isUser := s.userTokens[tok]; !ok && isUser {
			ok = true
			perm := PermNone
			if repo != nil {
				perm = s.permissionOf(repo, login)
			}
			covered = perm != PermNone
			if covered && r.Method != http.MethodGet && !canWrite(perm) {
				s.mu.Unlock()
				writeError(w, http.StatusForbidden, "Resource not accessible by personal access token")
				return
			}
			r = r.WithContext(withLogin(r.Context(), login))
		}
		s.mu.Unlock()
		if !ok {
			writeError(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		if !covered {
			writeError(w, http.StatusNotFound, "Not Found")
			return
		}
		h(w, r, repo)
	}
}

// tokenInstallation resolves an installation token. Caller holds mu.
func (s *Server) tokenInstallation(tok string) (*Installation, bool) {
	t, ok := s.tokens[tok]
	if !ok || !s.now().Before(t.expiresAt) {
		return nil, false
	}
	in, ok := s.installations[t.installationID]
	return in, ok
}

func (s *Server) repoJSON(r *Repo) *gh.Repository {
	vis := "public"
	if r.Private {
		vis = "private"
	}
	out := &gh.Repository{
		ID:            new(r.ID),
		NodeID:        new("R_" + strconv.FormatInt(r.ID, 10)),
		Name:          new(r.Name),
		FullName:      new(r.FullName()),
		Owner:         &gh.User{Login: new(r.Owner), ID: new(userID(r.Owner)), Type: new("User")},
		Private:       new(r.Private),
		Visibility:    new(vis),
		Fork:          new(r.Fork),
		DefaultBranch: new(r.DefaultBranch),
		HTMLURL:       new(s.URL + "/" + r.FullName()),
		CloneURL:      new(s.URL + "/" + r.FullName() + ".git"),
		URL:           new(s.URL + "/repos/" + r.FullName()),
	}
	if r.Parent != nil {
		out.Parent = s.repoJSON(r.Parent)
	}
	return out
}

func (s *Server) installationJSON(in *Installation) *gh.Installation {
	return &gh.Installation{
		ID:                  new(in.ID),
		AppID:               new(s.appID),
		AppSlug:             new(s.appSlug),
		TargetType:          new("Organization"),
		Account:             &gh.User{Login: new(in.Account), ID: new(userID(in.Account)), Type: new("Organization")},
		RepositorySelection: new("selected"),
		Permissions: &gh.InstallationPermissions{
			Contents:     new("write"),
			Metadata:     new("read"),
			Statuses:     new("write"),
			Checks:       new("write"),
			PullRequests: new("write"),
		},
		Events: []string{"push", "pull_request", "installation", "installation_repositories"},
	}
}

// userID derives a stable numeric ID from a login.
func userID(login string) int64 {
	var h int64 = 7
	for _, c := range login {
		h = h*31 + int64(c)
	}
	if h < 0 {
		h = -h
	}
	return h%1_000_000_000 + 1
}

func (s *Server) getApp(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, &gh.App{ID: new(s.appID), Slug: new(s.appSlug), Name: new(s.appSlug)})
}

func (s *Server) listInstallations(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*gh.Installation{}
	for _, in := range s.sortedInstallations() {
		out = append(out, s.installationJSON(in))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) sortedInstallations() []*Installation {
	out := make([]*Installation, 0, len(s.installations))
	for _, in := range s.installations {
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *Server) lookupInstallation(w http.ResponseWriter, r *http.Request) *Installation {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "Not Found")
		return nil
	}
	in := s.installations[id]
	if in == nil {
		writeError(w, http.StatusNotFound, "Not Found")
	}
	return in
}

func (s *Server) getInstallation(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in := s.lookupInstallation(w, r); in != nil {
		writeJSON(w, http.StatusOK, s.installationJSON(in))
	}
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := s.lookupInstallation(w, r)
	if in == nil {
		return
	}
	tok := "ghs_" + randomHex(18)
	exp := s.now().Add(tokenLifetime).UTC().Truncate(time.Second)
	s.tokens[tok] = token{installationID: in.ID, expiresAt: exp}
	repos := []*gh.Repository{}
	for _, rr := range in.Repos {
		repos = append(repos, s.repoJSON(rr))
	}
	writeJSON(w, http.StatusCreated, &gh.InstallationToken{
		Token:        new(tok),
		ExpiresAt:    &gh.Timestamp{Time: exp},
		Permissions:  s.installationJSON(in).Permissions,
		Repositories: repos,
	})
}

func (s *Server) getRepoInstallation(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := s.installationFor(r.PathValue("owner") + "/" + r.PathValue("repo"))
	if in == nil {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, http.StatusOK, s.installationJSON(in))
}

func (s *Server) getOrgInstallation(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range s.sortedInstallations() {
		if in.Account == r.PathValue("org") {
			writeJSON(w, http.StatusOK, s.installationJSON(in))
			return
		}
	}
	writeError(w, http.StatusNotFound, "Not Found")
}

func (s *Server) listInstallationRepos(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.tokenInstallation(bearer(r))
	if !ok {
		writeError(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	repos := []*gh.Repository{}
	for _, rr := range in.Repos {
		repos = append(repos, s.repoJSON(rr))
	}
	writeJSON(w, http.StatusOK, &gh.ListRepositories{TotalCount: new(len(repos)), Repositories: repos})
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.repoJSON(repo)
	if login, ok := loginFrom(r.Context()); ok {
		// GitHub adds the caller's permissions when a user asks.
		out.Permissions = permissionsJSON(s.permissionOf(repo, login))
	}
	writeJSON(w, http.StatusOK, out)
}

// permissionOf is login's permission on repo. Public repositories grant
// read to everyone; private ones nothing. Caller holds mu.
func (s *Server) permissionOf(repo *Repo, login string) string {
	if perm, ok := s.perms[repo.FullName()][login]; ok {
		return perm
	}
	if repo.Private {
		return PermNone
	}
	return PermRead
}

func (s *Server) getPermission(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	login := r.PathValue("user")
	perm := s.permissionOf(repo, login)
	// GitHub's "permission" field folds maintain into write and triage
	// into read; "role_name" keeps the exact role.
	legacy := perm
	switch perm {
	case PermMaintain:
		legacy = PermWrite
	case PermTriage:
		legacy = PermRead
	}
	writeJSON(w, http.StatusOK, &gh.RepositoryPermissionLevel{
		Permission: new(legacy),
		RoleName:   new(perm),
		User:       &gh.User{Login: new(login), ID: new(userID(login))},
	})
}

var statusStates = map[string]bool{"error": true, "failure": true, "pending": true, "success": true}

func (s *Server) createStatus(w http.ResponseWriter, r *http.Request, repo *Repo) {
	var in gh.RepoStatus
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	if !statusStates[in.GetState()] {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: state must be error, failure, pending or success")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := &Status{
		ID:          s.id(),
		SHA:         r.PathValue("sha"),
		State:       in.GetState(),
		Context:     in.GetContext(),
		Description: in.GetDescription(),
		TargetURL:   in.GetTargetURL(),
		CreatedAt:   s.now().UTC(),
	}
	if st.Context == "" {
		st.Context = "default"
	}
	key := repo.FullName() + "@" + st.SHA
	s.statuses[key] = append(s.statuses[key], st)
	writeJSON(w, http.StatusCreated, statusJSON(st))
}

func statusJSON(st *Status) *gh.RepoStatus {
	return &gh.RepoStatus{
		ID:          new(st.ID),
		State:       new(st.State),
		Context:     new(st.Context),
		Description: new(st.Description),
		TargetURL:   new(st.TargetURL),
		CreatedAt:   &gh.Timestamp{Time: st.CreatedAt},
		UpdatedAt:   &gh.Timestamp{Time: st.CreatedAt},
	}
}

func (s *Server) listStatuses(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.statuses[repo.FullName()+"@"+r.PathValue("ref")]
	// GitHub lists newest first.
	out := []*gh.RepoStatus{}
	for i := len(list) - 1; i >= 0; i-- {
		out = append(out, statusJSON(list[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

var (
	checkStatuses    = map[string]bool{"queued": true, "in_progress": true, "completed": true}
	checkConclusions = map[string]bool{
		"action_required": true, "cancelled": true, "failure": true, "neutral": true,
		"success": true, "skipped": true, "stale": true, "timed_out": true,
	}
)

// checkRunInput is the request body for create and update.
type checkRunInput struct {
	Name        *string       `json:"name"`
	HeadSHA     *string       `json:"head_sha"`
	DetailsURL  *string       `json:"details_url"`
	ExternalID  *string       `json:"external_id"`
	Status      *string       `json:"status"`
	Conclusion  *string       `json:"conclusion"`
	StartedAt   *gh.Timestamp `json:"started_at"`
	CompletedAt *gh.Timestamp `json:"completed_at"`
	Output      *struct {
		Title   *string `json:"title"`
		Summary *string `json:"summary"`
	} `json:"output"`
}

func (s *Server) applyCheckRun(c *CheckRun, in checkRunInput) string {
	if in.Name != nil {
		c.Name = *in.Name
	}
	if in.DetailsURL != nil {
		c.DetailsURL = *in.DetailsURL
	}
	if in.ExternalID != nil {
		c.ExternalID = *in.ExternalID
	}
	if in.Status != nil {
		if !checkStatuses[*in.Status] {
			return "status must be queued, in_progress or completed"
		}
		c.Status = *in.Status
	}
	if in.Conclusion != nil {
		if !checkConclusions[*in.Conclusion] {
			return "conclusion is not one of GitHub's values"
		}
		c.Conclusion = *in.Conclusion
		c.Status = "completed"
	}
	if c.Status == "completed" && c.Conclusion == "" {
		return "conclusion is required when status is completed"
	}
	if in.StartedAt != nil {
		t := in.StartedAt.Time
		c.StartedAt = &t
	}
	if in.CompletedAt != nil {
		t := in.CompletedAt.Time
		c.CompletedAt = &t
	} else if c.Status == "completed" && c.CompletedAt == nil {
		t := s.now().UTC()
		c.CompletedAt = &t
	}
	if in.Output != nil {
		if in.Output.Title != nil {
			c.Title = *in.Output.Title
		}
		if in.Output.Summary != nil {
			c.Summary = *in.Output.Summary
		}
	}
	return ""
}

func checkRunJSON(c *CheckRun) *gh.CheckRun {
	out := &gh.CheckRun{
		ID:         new(c.ID),
		Name:       new(c.Name),
		HeadSHA:    new(c.HeadSHA),
		Status:     new(c.Status),
		DetailsURL: new(c.DetailsURL),
		ExternalID: new(c.ExternalID),
		Output:     &gh.CheckRunOutput{Title: new(c.Title), Summary: new(c.Summary)},
	}
	if c.Conclusion != "" {
		out.Conclusion = new(c.Conclusion)
	}
	if c.StartedAt != nil {
		out.StartedAt = &gh.Timestamp{Time: *c.StartedAt}
	}
	if c.CompletedAt != nil {
		out.CompletedAt = &gh.Timestamp{Time: *c.CompletedAt}
	}
	return out
}

func (s *Server) createCheckRun(w http.ResponseWriter, r *http.Request, repo *Repo) {
	var in checkRunInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	if in.Name == nil || *in.Name == "" || in.HeadSHA == nil || *in.HeadSHA == "" {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: name and head_sha are required")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &CheckRun{ID: s.id(), Repo: repo.FullName(), HeadSHA: *in.HeadSHA, Status: "queued"}
	if msg := s.applyCheckRun(c, in); msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: "+msg)
		return
	}
	s.checkRuns[c.ID] = c
	writeJSON(w, http.StatusCreated, checkRunJSON(c))
}

func (s *Server) findCheckRun(w http.ResponseWriter, r *http.Request, repo *Repo) *CheckRun {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c := s.checkRuns[id]
	if c == nil || c.Repo != repo.FullName() {
		writeError(w, http.StatusNotFound, "Not Found")
		return nil
	}
	return c
}

func (s *Server) updateCheckRun(w http.ResponseWriter, r *http.Request, repo *Repo) {
	var in checkRunInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.findCheckRun(w, r, repo)
	if c == nil {
		return
	}
	next := *c
	if msg := s.applyCheckRun(&next, in); msg != "" {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: "+msg)
		return
	}
	*c = next
	writeJSON(w, http.StatusOK, checkRunJSON(c))
}

func (s *Server) getCheckRun(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.findCheckRun(w, r, repo); c != nil {
		writeJSON(w, http.StatusOK, checkRunJSON(c))
	}
}

func (s *Server) listCheckRuns(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runs := []*gh.CheckRun{}
	for _, c := range s.checkRuns {
		if c.Repo == repo.FullName() && c.HeadSHA == r.PathValue("ref") {
			runs = append(runs, checkRunJSON(c))
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].GetID() < runs[j].GetID() })
	writeJSON(w, http.StatusOK, &gh.ListCheckRunsResults{Total: new(len(runs)), CheckRuns: runs})
}
