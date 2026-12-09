// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	gh "github.com/google/go-github/v93/github"
)

// OAuth web flow and the user API. The fake has users that belong to
// organisations; /login/oauth/authorize approves at once as the user set
// with SetOAuthUser (no consent screen), so a sign-in test can drive the
// whole flow with an HTTP client that follows redirects.

// codeLifetime matches GitHub's OAuth codes (10 minutes).
const codeLifetime = 10 * time.Minute

// User is a GitHub account that can sign in.
type User struct {
	Login string
	Name  string
	Email string
	// Orgs are the organisations the user is a member of.
	Orgs []string
}

type oauthCode struct {
	login       string
	redirectURI string
	expiresAt   time.Time
}

type loginKey struct{}

func withLogin(ctx context.Context, login string) context.Context {
	return context.WithValue(ctx, loginKey{}, login)
}

func loginFrom(ctx context.Context) (string, bool) {
	l, ok := ctx.Value(loginKey{}).(string)
	return l, ok
}

// AddUser creates (or replaces) a GitHub user. Name defaults to the
// login; an empty Email means the account has no public or verified
// address.
func (s *Server) AddUser(u User) *User {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := u
	if cp.Name == "" {
		cp.Name = cp.Login
	}
	cp.Orgs = append([]string(nil), u.Orgs...)
	s.users[u.Login] = &cp
	return &cp
}

// SignIn is SetOAuthUser: the account the authorize page approves for.
func (s *Server) SignIn(login string) { s.SetOAuthUser(login) }

// SetOAuthUser chooses who /login/oauth/authorize signs in as. The user is
// created without organisations if unknown.
func (s *Server) SetOAuthUser(login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users[login] == nil {
		s.users[login] = &User{Login: login, Name: login, Email: login + "@users.noreply.github.com"}
	}
	s.oauthUser = login
}

// UserToken mints an OAuth user token for login without the web flow.
func (s *Server) UserToken(login string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users[login] == nil {
		s.users[login] = &User{Login: login, Name: login, Email: login + "@users.noreply.github.com"}
	}
	tok := "gho_" + randomHex(18)
	s.userTokens[tok] = login
	return tok
}

// authorize auto-approves: it redirects to redirect_uri with a code for the
// configured user and the caller's state.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect := q.Get("redirect_uri")
	s.mu.Lock()
	login := s.oauthUser
	if l := q.Get("login"); l != "" && s.users[l] != nil {
		// A test may pick the account per request, like a second browser.
		login = l
	}
	clientOK := s.oauthClientID == "" || q.Get("client_id") == s.oauthClientID
	s.mu.Unlock()
	if !clientOK {
		writeError(w, http.StatusNotFound, "Not Found (unknown client_id)")
		return
	}
	u, err := url.Parse(redirect)
	if redirect == "" || err != nil || !u.IsAbs() {
		writeError(w, http.StatusBadRequest, "redirect_uri must be an absolute URL")
		return
	}
	v := u.Query()
	if login == "" {
		v.Set("error", "access_denied")
		v.Set("error_description", "The fake has no OAuth user (SetOAuthUser).")
	} else {
		code := randomHex(10)
		s.mu.Lock()
		s.codes[code] = oauthCode{login: login, redirectURI: redirect, expiresAt: s.now().Add(codeLifetime)}
		s.mu.Unlock()
		v.Set("code", code)
	}
	if st := q.Get("state"); st != "" {
		v.Set("state", st)
	}
	u.RawQuery = v.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// accessToken exchanges a code. Like GitHub it answers form-encoded unless
// the client asks for JSON, and reports errors with 200 and an "error"
// field.
func (s *Server) accessToken(w http.ResponseWriter, r *http.Request) {
	params := url.Values{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "Problems parsing JSON")
			return
		}
		for k, v := range body {
			params.Set(k, v)
		}
	} else {
		if err := r.ParseForm(); err != nil {
			writeError(w, http.StatusBadRequest, "Problems parsing form")
			return
		}
		params = r.Form
	}
	id, sec := params.Get("client_id"), params.Get("client_secret")
	if bu, bp, ok := r.BasicAuth(); ok {
		id, sec = bu, bp
	}
	answer := func(v map[string]string) {
		if strings.Contains(r.Header.Get("Accept"), "application/json") {
			writeJSON(w, http.StatusOK, v)
			return
		}
		form := url.Values{}
		for k, x := range v {
			form.Set(k, x)
		}
		w.Header().Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		_, _ = w.Write([]byte(form.Encode()))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.oauthClientID != "" && (id != s.oauthClientID || sec != s.oauthClientSecret) {
		answer(map[string]string{"error": "incorrect_client_credentials", "error_description": "The client_id and/or client_secret passed are incorrect."})
		return
	}
	c, ok := s.codes[params.Get("code")]
	delete(s.codes, params.Get("code"))
	if !ok || !s.now().Before(c.expiresAt) ||
		(params.Get("redirect_uri") != "" && params.Get("redirect_uri") != c.redirectURI) {
		answer(map[string]string{"error": "bad_verification_code", "error_description": "The code passed is incorrect or expired."})
		return
	}
	tok := "gho_" + randomHex(18)
	s.userTokens[tok] = c.login
	answer(map[string]string{"access_token": tok, "token_type": "bearer", "scope": "read:org,read:user,user:email"})
}

// asUser wraps a handler that needs a user's OAuth token.
func (s *Server) asUser(h func(http.ResponseWriter, *http.Request, *User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		u := s.users[s.userTokens[bearer(r)]]
		s.mu.Unlock()
		if u == nil {
			writeError(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		h(w, r, u)
	}
}

func (s *Server) getUser(w http.ResponseWriter, _ *http.Request, u *User) {
	out := &gh.User{
		Login: new(u.Login), ID: new(userID(u.Login)), Type: new("User"),
		Name: new(u.Name), AvatarURL: new(s.URL + "/avatars/" + u.Login),
	}
	if u.Email != "" {
		out.Email = new(u.Email)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getUserEmails(w http.ResponseWriter, _ *http.Request, u *User) {
	out := []*gh.UserEmail{}
	if u.Email != "" {
		out = append(out, &gh.UserEmail{
			Email: new(u.Email), Primary: new(true), Verified: new(true), Visibility: new("private"),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func orgJSON(org string) *gh.Organization {
	return &gh.Organization{Login: new(org), ID: new(userID(org)), Type: new("Organization")}
}

func (s *Server) getUserOrgs(w http.ResponseWriter, _ *http.Request, u *User) {
	out := []*gh.Organization{}
	for _, o := range u.Orgs {
		out = append(out, orgJSON(o))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getUserMembership(w http.ResponseWriter, r *http.Request, u *User) {
	org := r.PathValue("org")
	if !slices.Contains(u.Orgs, org) {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, http.StatusOK, &gh.Membership{
		State: new("active"), Role: new("member"),
		Organization: orgJSON(org),
		User:         &gh.User{Login: new(u.Login), ID: new(userID(u.Login))},
	})
}

// checkOrgMember answers 204 for a member and 404 otherwise, for any
// caller (GitHub answers 302 to non-members of the org; callers that only
// check for 204 behave the same).
func (s *Server) checkOrgMember(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	u := s.users[r.PathValue("user")]
	s.mu.Unlock()
	if u == nil || !slices.Contains(u.Orgs, r.PathValue("org")) {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// userCanSee reports whether login can read at least one of in's repos.
// Caller holds mu.
func (s *Server) userRepos(in *Installation, login string) []*Repo {
	out := []*Repo{}
	for _, r := range in.Repos {
		if s.permissionOf(r, login) != PermNone {
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) listUserInstallations(w http.ResponseWriter, _ *http.Request, u *User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*gh.Installation{}
	for _, in := range s.sortedInstallations() {
		if len(s.userRepos(in, u.Login)) > 0 || slices.Contains(u.Orgs, in.Account) || in.Account == u.Login {
			out = append(out, s.installationJSON(in))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"total_count": len(out), "installations": out})
}

func (s *Server) listUserInstallationRepos(w http.ResponseWriter, r *http.Request, u *User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	in := s.installations[id]
	if in == nil {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	repos := []*gh.Repository{}
	for _, rr := range s.userRepos(in, u.Login) {
		j := s.repoJSON(rr)
		j.Permissions = permissionsJSON(s.permissionOf(rr, u.Login))
		repos = append(repos, j)
	}
	writeJSON(w, http.StatusOK, &gh.ListRepositories{TotalCount: new(len(repos)), Repositories: repos})
}

func canWrite(perm string) bool {
	return perm == PermAdmin || perm == PermMaintain || perm == PermWrite
}

// permissionsJSON is the "permissions" object GitHub adds to a repository
// for the user asking.
func permissionsJSON(perm string) *gh.RepositoryPermissions {
	return &gh.RepositoryPermissions{
		Admin:    new(perm == PermAdmin),
		Maintain: new(perm == PermAdmin || perm == PermMaintain),
		Push:     new(canWrite(perm)),
		Triage:   new(canWrite(perm) || perm == PermTriage),
		Pull:     new(perm != PermNone),
	}
}
