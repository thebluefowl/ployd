// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

// The OAuth web flow ("Sign in with GitHub") and the user endpoints a
// signed-in user's token reaches. Added for WP-03 sign-in.
//
// GitHub serves the web flow on github.com and the API on api.github.com;
// the fake serves both at URL, so point the OAuth base URL at URL too.

import (
	"net/http"
	"net/url"
	"sort"
	"strings"

	gh "github.com/google/go-github/v93/github"
)

// User is a GitHub account that can sign in through OAuth.
type User struct {
	Login string
	Name  string
	// Email is the primary, verified address; empty for none.
	Email string
	// Orgs are the organisations the user is a member of.
	Orgs []string
}

type oauthState struct {
	users      map[string]*User  // by login
	codes      map[string]string // code -> login
	userTokens map[string]string // token -> login
	signedIn   string            // the login the browser is "signed in to GitHub" as
}

// AddUser registers (or replaces) a GitHub user.
func (s *Server) AddUser(u User) *User {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := u
	cp.Orgs = append([]string(nil), u.Orgs...)
	s.oauth.users[strings.ToLower(u.Login)] = &cp
	return &cp
}

// SignIn makes login the account the fake's authorize page approves for;
// it must have been added with AddUser. A `login` query parameter on the
// authorize URL overrides it.
func (s *Server) SignIn(login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauth.signedIn = login
}

// UserToken returns a user access token for login, as the OAuth exchange
// would, for tests that skip the browser part.
func (s *Server) UserToken(login string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok := "gho_" + randomHex(18)
	s.oauth.userTokens[tok] = strings.ToLower(login)
	return tok
}

// authorize approves at once and redirects to redirect_uri with a code.
func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect := q.Get("redirect_uri")
	if q.Get("client_id") == "" || redirect == "" {
		writeError(w, http.StatusBadRequest, "client_id and redirect_uri are required")
		return
	}
	s.mu.Lock()
	login := q.Get("login")
	if login == "" {
		login = s.oauth.signedIn
	}
	_, known := s.oauth.users[strings.ToLower(login)]
	code := randomHex(10)
	if known {
		s.oauth.codes[code] = strings.ToLower(login)
	}
	s.mu.Unlock()
	if !known {
		writeError(w, http.StatusUnauthorized, "nobody is signed in to the fake GitHub (call SignIn)")
		return
	}
	u, err := url.Parse(redirect)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad redirect_uri")
		return
	}
	v := u.Query()
	v.Set("code", code)
	v.Set("state", q.Get("state"))
	u.RawQuery = v.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// accessToken exchanges a code for a user token (single use).
func (s *Server) oauthAccessToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"error": "bad_request"})
		return
	}
	code := r.Form.Get("code")
	s.mu.Lock()
	login, ok := s.oauth.codes[code]
	delete(s.oauth.codes, code)
	tok := ""
	if ok && r.Form.Get("client_id") != "" {
		tok = "gho_" + randomHex(18)
		s.oauth.userTokens[tok] = login
	}
	s.mu.Unlock()
	if tok == "" {
		// GitHub answers 200 with an error field.
		writeJSON(w, http.StatusOK, map[string]string{"error": "bad_verification_code",
			"error_description": "The code passed is incorrect or expired."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"access_token": tok, "token_type": "bearer",
		"scope": "read:user,user:email,read:org"})
}

func (s *Server) tokenUser(r *http.Request) *User {
	s.mu.Lock()
	defer s.mu.Unlock()
	login, ok := s.oauth.userTokens[bearer(r)]
	if !ok {
		return nil
	}
	return s.oauth.users[login]
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	u := s.tokenUser(r)
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	out := &gh.User{Login: new(u.Login), ID: new(userID(u.Login)), Type: new("User"),
		AvatarURL: new(s.URL + "/avatars/" + u.Login)}
	if u.Name != "" {
		out.Name = new(u.Name)
	}
	if u.Email != "" {
		out.Email = new(u.Email)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) listUserEmails(w http.ResponseWriter, r *http.Request) {
	u := s.tokenUser(r)
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	out := []*gh.UserEmail{}
	if u.Email != "" {
		out = append(out, &gh.UserEmail{Email: new(u.Email), Primary: new(true), Verified: new(true)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) listUserOrgs(w http.ResponseWriter, r *http.Request) {
	u := s.tokenUser(r)
	if u == nil {
		writeError(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	orgs := append([]string(nil), u.Orgs...)
	sort.Strings(orgs)
	out := []*gh.Organization{}
	for _, o := range orgs {
		out = append(out, &gh.Organization{Login: new(o), ID: new(userID(o))})
	}
	writeJSON(w, http.StatusOK, out)
}
