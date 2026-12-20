// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"encoding/json"
	"net/http"
	"sort"
)

// Control endpoints, mounted when Options.Control is set (cmd/fake-github
// does). They let a test that cannot call the fake's Go API (the kind e2e
// suite, through a port-forward) change a repository and trigger pushes.
// They are not authenticated: the fake only ever runs in test clusters.
//
//	GET  /__fake/state   apps, installations, repos and branch heads
//	POST /__fake/commit  {"repo":"o/r","branch":"main","message":"...","files":{"path":"content"|null}}
//	POST /__fake/push    {"repo":"o/r","branch":"main"} plus, optionally,
//	                     "message" and "files" to commit first; sends a
//	                     signed push webhook for the branch's head
//	POST /__fake/merge-pull  {"repo":"o/r","number":1}: merges a pull request
//	                     opened through the REST API and sends the push for
//	                     its base branch (answers like /__fake/push)

// ControlCommit is the body of /__fake/commit (and the optional part of
// /__fake/push).
type ControlCommit struct {
	Repo    string `json:"repo"`
	Branch  string `json:"branch"`
	Message string `json:"message,omitempty"`
	// Files maps a path to its new content; null deletes it.
	Files map[string]*string `json:"files,omitempty"`
}

// ControlPushResult is the answer to /__fake/push.
type ControlPushResult struct {
	SHA        string `json:"sha"`
	Before     string `json:"before"`
	DeliveryID string `json:"deliveryId"`
	// StatusCode is the webhook receiver's answer (0 if unreachable).
	StatusCode int    `json:"statusCode"`
	Response   string `json:"response,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ControlState is the answer to /__fake/state.
type ControlState struct {
	AppID         int64                 `json:"appId"`
	AppSlug       string                `json:"appSlug"`
	OAuthUser     string                `json:"oauthUser,omitempty"`
	Installations []ControlInstallation `json:"installations"`
	Repos         []ControlRepo         `json:"repos"`
}

// ControlInstallation is one installation in ControlState.
type ControlInstallation struct {
	ID      int64    `json:"id"`
	Account string   `json:"account"`
	Repos   []string `json:"repos"`
}

// ControlRepo is one repository in ControlState.
type ControlRepo struct {
	FullName       string            `json:"fullName"`
	ID             int64             `json:"id"`
	DefaultBranch  string            `json:"defaultBranch"`
	Private        bool              `json:"private"`
	InstallationID int64             `json:"installationId,omitempty"`
	Heads          map[string]string `json:"heads"`
}

func (s *Server) controlRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /__fake/state", s.controlState)
	m.HandleFunc("POST /__fake/commit", s.controlCommit)
	m.HandleFunc("POST /__fake/push", s.controlPush)
	m.HandleFunc("POST /__fake/merge-pull", s.controlMergePull)
	s.previewControlRoutes(m)
}

// State returns what /__fake/state reports.
func (s *Server) State() ControlState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := ControlState{AppID: s.appID, AppSlug: s.appSlug, OAuthUser: s.oauthUser,
		Installations: []ControlInstallation{}, Repos: []ControlRepo{}}
	for _, in := range s.sortedInstallations() {
		ci := ControlInstallation{ID: in.ID, Account: in.Account, Repos: []string{}}
		for _, r := range in.Repos {
			ci.Repos = append(ci.Repos, r.FullName())
		}
		st.Installations = append(st.Installations, ci)
	}
	for name, r := range s.repos {
		cr := ControlRepo{FullName: name, ID: r.ID, DefaultBranch: r.DefaultBranch, Private: r.Private, Heads: map[string]string{}}
		if in := s.installationFor(name); in != nil {
			cr.InstallationID = in.ID
		}
		prefix := name + "#"
		for k, sha := range s.heads {
			if len(k) > len(prefix) && k[:len(prefix)] == prefix {
				cr.Heads[k[len(prefix):]] = sha
			}
		}
		st.Repos = append(st.Repos, cr)
	}
	sort.Slice(st.Repos, func(i, j int) bool { return st.Repos[i].FullName < st.Repos[j].FullName })
	return st
}

func (s *Server) controlState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.State())
}

// decodeControl reads a ControlCommit and finds its repository.
func (s *Server) decodeControl(w http.ResponseWriter, r *http.Request) (ControlCommit, *Repo, bool) {
	var in ControlCommit
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return in, nil, false
	}
	s.mu.Lock()
	repo := s.repos[in.Repo]
	s.mu.Unlock()
	if repo == nil {
		writeError(w, http.StatusNotFound, errNoRepo.Error()+": "+in.Repo)
		return in, nil, false
	}
	if in.Branch == "" {
		in.Branch = repo.DefaultBranch
	}
	return in, repo, true
}

func (s *Server) applyControlCommit(in ControlCommit, repo *Repo) (string, error) {
	changes := map[string][]byte{}
	for p, c := range in.Files {
		if c == nil {
			changes[p] = nil
			continue
		}
		changes[p] = []byte(*c)
	}
	return s.Commit(repo, in.Branch, in.Message, changes)
}

func (s *Server) controlCommit(w http.ResponseWriter, r *http.Request) {
	in, repo, ok := s.decodeControl(w, r)
	if !ok {
		return
	}
	sha, err := s.applyControlCommit(in, repo)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sha": sha})
}

func (s *Server) controlPush(w http.ResponseWriter, r *http.Request) {
	in, repo, ok := s.decodeControl(w, r)
	if !ok {
		return
	}
	if len(in.Files) > 0 {
		if _, err := s.applyControlCommit(in, repo); err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}
	s.mu.Lock()
	before := s.pushed[repo.FullName()+"#"+in.Branch]
	s.mu.Unlock()
	if before == "" {
		before = zeroSHA
	}
	d, err := s.PushHead(r.Context(), repo, in.Branch)
	res := ControlPushResult{SHA: s.Head(repo, in.Branch), Before: before, DeliveryID: d.ID,
		StatusCode: d.StatusCode, Response: string(d.ResponseBody)}
	if err != nil {
		res.Error = err.Error()
		// The push was attempted; report the receiver's failure as a 502.
		writeJSON(w, http.StatusBadGateway, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) controlMergePull(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Repo   string `json:"repo"`
		Number int    `json:"number"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return
	}
	s.mu.Lock()
	repo := s.repos[in.Repo]
	s.mu.Unlock()
	if repo == nil {
		writeError(w, http.StatusNotFound, errNoRepo.Error()+": "+in.Repo)
		return
	}
	if _, err := s.MergePull(repo, in.Number); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.mu.Lock()
	var base string
	for _, p := range s.pulls[repo.FullName()] {
		if p.Number == in.Number {
			base = p.Base
		}
	}
	before := s.pushed[repo.FullName()+"#"+base]
	s.mu.Unlock()
	if before == "" {
		before = zeroSHA
	}
	d, err := s.PushHead(r.Context(), repo, base)
	res := ControlPushResult{SHA: s.Head(repo, base), Before: before, DeliveryID: d.ID,
		StatusCode: d.StatusCode, Response: string(d.ResponseBody)}
	if err != nil {
		res.Error = err.Error()
		writeJSON(w, http.StatusBadGateway, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
