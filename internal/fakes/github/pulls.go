// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"crypto/sha1" //nolint:gosec // blob ids look like git's; not a security use
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"

	gh "github.com/google/go-github/v93/github"
)

// Writes through the REST API, as the Vercel import (WP-26) makes them:
// create a branch, commit a file to it, open a pull request, merge it.

// Pull is a pull request opened through the API.
type Pull struct {
	Number int
	Title  string
	Body   string
	Head   string // branch
	Base   string // branch
	Merged bool
	// baseSHA is the base head when the PR was opened: the files the head
	// changed since then are what a merge brings in.
	baseSHA string
}

// Pulls returns the pull requests opened through the API on r.
func (s *Server) Pulls(r *Repo) []Pull {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Pull, 0, len(s.pulls[r.FullName()]))
	for _, p := range s.pulls[r.FullName()] {
		out = append(out, *p)
	}
	return out
}

// MergePull merges pull request number into its base branch (the files it
// changed, as one commit on top of the base head) and returns that commit.
func (s *Server) MergePull(r *Repo, number int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mergeLocked(r, number)
}

func (s *Server) mergeLocked(r *Repo, number int) (string, error) {
	var p *Pull
	for _, c := range s.pulls[r.FullName()] {
		if c.Number == number {
			p = c
		}
	}
	if p == nil || p.Merged {
		return "", fmt.Errorf("fake github: no open pull request %d", number)
	}
	base := s.commits[r.FullName()+"@"+p.baseSHA]
	head := s.commits[r.FullName()+"@"+s.heads[r.FullName()+"#"+p.Head]]
	cur := s.commits[r.FullName()+"@"+s.heads[r.FullName()+"#"+p.Base]]
	if base == nil || head == nil || cur == nil {
		return "", fmt.Errorf("fake github: pull request %d has lost its branches", number)
	}
	files := copyFiles(cur.Files)
	for name, b := range head.Files {
		if old, ok := base.Files[name]; !ok || string(old) != string(b) {
			files[name] = append([]byte(nil), b...)
		}
	}
	p.Merged = true
	return s.commitLocked(r, p.Base, fmt.Sprintf("Merge pull request #%d from %s", number, p.Head), files), nil
}

func blobSHA(b []byte) string {
	h := sha1.New() //nolint:gosec // see import
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) pullRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /repos/{owner}/{repo}/contents/{path...}", s.repo(s.getContents))
	m.HandleFunc("PUT /repos/{owner}/{repo}/contents/{path...}", s.repo(s.putContents))
	m.HandleFunc("POST /repos/{owner}/{repo}/git/refs", s.repo(s.createRef))
	m.HandleFunc("POST /repos/{owner}/{repo}/pulls", s.repo(s.createPull))
	m.HandleFunc("PUT /repos/{owner}/{repo}/pulls/{number}/merge", s.repo(s.mergePull))
}

func (s *Server) getContents(w http.ResponseWriter, r *http.Request, repo *Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.resolve(repo, r.URL.Query().Get("ref"))
	p := cleanPath(r.PathValue("path"))
	var b []byte
	ok := false
	if c != nil {
		b, ok = c.Files[p]
	}
	if !ok {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, http.StatusOK, &gh.RepositoryContent{
		Type: new("file"), Encoding: new("base64"), Name: new(path.Base(p)), Path: new(p),
		SHA: new(blobSHA(b)), Size: new(len(b)), Content: new(base64.StdEncoding.EncodeToString(b)),
	})
}

func (s *Server) putContents(w http.ResponseWriter, r *http.Request, repo *Repo) {
	var in struct {
		Message string `json:"message"`
		Content string `json:"content"`
		Branch  string `json:"branch"`
		SHA     string `json:"sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	b, err := base64.StdEncoding.DecodeString(in.Content)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "content is not valid Base64")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.Branch == "" {
		in.Branch = repo.DefaultBranch
	}
	head := s.heads[repo.FullName()+"#"+in.Branch]
	if head == "" {
		writeError(w, http.StatusNotFound, "Branch "+in.Branch+" not found")
		return
	}
	p := cleanPath(r.PathValue("path"))
	files := copyFiles(s.commits[repo.FullName()+"@"+head].Files)
	if old, ok := files[p]; ok && in.SHA != blobSHA(old) {
		writeError(w, http.StatusUnprocessableEntity, p+" does not match "+in.SHA)
		return
	}
	files[p] = b
	sha := s.commitLocked(repo, in.Branch, in.Message, files)
	writeJSON(w, http.StatusCreated, &gh.RepositoryContentResponse{
		Content: &gh.RepositoryContent{Path: new(p), SHA: new(blobSHA(b))},
		Commit:  gh.Commit{SHA: new(sha), Message: new(in.Message)},
	})
}

func (s *Server) createRef(w http.ResponseWriter, r *http.Request, repo *Repo) {
	var in struct{ Ref, SHA string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	branch, ok := strings.CutPrefix(in.Ref, "refs/heads/")
	s.mu.Lock()
	defer s.mu.Unlock()
	key := repo.FullName() + "#" + branch
	switch {
	case !ok || branch == "":
		writeError(w, http.StatusUnprocessableEntity, "Reference update failed")
	case s.heads[key] != "":
		writeError(w, http.StatusUnprocessableEntity, "Reference already exists")
	case s.commits[repo.FullName()+"@"+in.SHA] == nil:
		writeError(w, http.StatusUnprocessableEntity, "Object does not exist")
	default:
		s.heads[key] = in.SHA
		writeJSON(w, http.StatusCreated, &gh.Reference{Ref: &in.Ref, Object: &gh.GitObject{SHA: &in.SHA, Type: new("commit")}})
	}
}

func (s *Server) createPull(w http.ResponseWriter, r *http.Request, repo *Repo) {
	var in struct{ Title, Body, Head, Base string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	base := s.heads[repo.FullName()+"#"+in.Base]
	if base == "" || s.heads[repo.FullName()+"#"+in.Head] == "" {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: head or base does not exist")
		return
	}
	p := &Pull{Number: len(s.pulls[repo.FullName()]) + 1, Title: in.Title, Body: in.Body, Head: in.Head, Base: in.Base, baseSHA: base}
	s.pulls[repo.FullName()] = append(s.pulls[repo.FullName()], p)
	writeJSON(w, http.StatusCreated, &gh.PullRequest{
		Number: &p.Number, Title: &p.Title, State: new("open"),
		HTMLURL: new(s.URL + "/" + repo.FullName() + "/pull/" + strconv.Itoa(p.Number)),
		Head:    &gh.PullRequestBranch{Ref: &p.Head}, Base: &gh.PullRequestBranch{Ref: &p.Base},
	})
}

func (s *Server) mergePull(w http.ResponseWriter, r *http.Request, repo *Repo) {
	n, _ := strconv.Atoi(r.PathValue("number"))
	s.mu.Lock()
	defer s.mu.Unlock()
	sha, err := s.mergeLocked(repo, n)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, &gh.PullRequestMergeResult{SHA: &sha, Merged: new(true), Message: new("Pull Request successfully merged")})
}
