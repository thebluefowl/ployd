// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	gh "github.com/google/go-github/v93/github"
)

// Deployment is a GitHub Deployment the code under test created, with its
// statuses (oldest first).
type Deployment struct {
	ID          int64
	Repo        string
	Ref         string
	Environment string
	Description string
	Statuses    []DeploymentStatus
	CreatedAt   time.Time
}

// DeploymentStatus is one status of a Deployment.
type DeploymentStatus struct {
	ID             int64
	State          string
	EnvironmentURL string
	Description    string
}

// Comment is an issue or pull request comment the code under test created
// (and maybe edited).
type Comment struct {
	ID     int64
	Repo   string
	Number int
	Body   string
	Edits  int
}

// extra holds the deployment and comment state, under its own lock.
type extra struct {
	once        sync.Once
	mu          sync.Mutex
	deployments map[int64]*Deployment
	comments    map[int64]*Comment
}

func (s *Server) extra() *extra {
	x := &s.ext
	x.once.Do(func() {
		x.deployments = map[int64]*Deployment{}
		x.comments = map[int64]*Comment{}
	})
	return x
}

func (s *Server) nextExtraID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.id()
}

func (s *Server) deploymentRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /repos/{owner}/{repo}/deployments", s.repo(s.createDeployment))
	m.HandleFunc("POST /repos/{owner}/{repo}/deployments/{id}/statuses", s.repo(s.createDeploymentStatus))
	m.HandleFunc("POST /repos/{owner}/{repo}/issues/{number}/comments", s.repo(s.createComment))
	m.HandleFunc("PATCH /repos/{owner}/{repo}/issues/comments/{id}", s.repo(s.editComment))
}

var deploymentStates = map[string]bool{"error": true, "failure": true, "inactive": true, "in_progress": true,
	"queued": true, "pending": true, "success": true}

func (s *Server) createDeployment(w http.ResponseWriter, r *http.Request, repo *Repo) {
	var in gh.DeploymentRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Ref == "" {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: ref is required")
		return
	}
	d := &Deployment{ID: s.nextExtraID(), Repo: repo.FullName(), Ref: in.Ref, Environment: in.GetEnvironment(),
		Description: in.GetDescription(), CreatedAt: s.now().UTC()}
	if d.Environment == "" {
		d.Environment = "production"
	}
	x := s.extra()
	x.mu.Lock()
	x.deployments[d.ID] = d
	x.mu.Unlock()
	writeJSON(w, http.StatusCreated, &gh.Deployment{ID: new(d.ID), Ref: new(d.Ref), Environment: new(d.Environment),
		Description: new(d.Description)})
}

func (s *Server) createDeploymentStatus(w http.ResponseWriter, r *http.Request, repo *Repo) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var in gh.DeploymentStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || !deploymentStates[in.State] {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: bad state")
		return
	}
	x := s.extra()
	x.mu.Lock()
	d := x.deployments[id]
	if d == nil || d.Repo != repo.FullName() {
		x.mu.Unlock()
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	st := DeploymentStatus{ID: s.nextExtraID(), State: in.State, EnvironmentURL: in.GetEnvironmentURL(),
		Description: in.GetDescription()}
	d.Statuses = append(d.Statuses, st)
	x.mu.Unlock()
	writeJSON(w, http.StatusCreated, &gh.DeploymentStatus{ID: new(st.ID), State: new(st.State)})
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request, repo *Repo) {
	n, err := strconv.Atoi(r.PathValue("number"))
	var in gh.IssueCommentRequest
	if err != nil || json.NewDecoder(r.Body).Decode(&in) != nil || in.Body == "" {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: body is required")
		return
	}
	c := &Comment{ID: s.nextExtraID(), Repo: repo.FullName(), Number: n, Body: in.Body}
	x := s.extra()
	x.mu.Lock()
	x.comments[c.ID] = c
	x.mu.Unlock()
	writeJSON(w, http.StatusCreated, &gh.IssueComment{ID: new(c.ID), Body: new(c.Body)})
}

func (s *Server) editComment(w http.ResponseWriter, r *http.Request, repo *Repo) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var in gh.IssueCommentRequest
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Body == "" {
		writeError(w, http.StatusUnprocessableEntity, "Validation Failed: body is required")
		return
	}
	x := s.extra()
	x.mu.Lock()
	defer x.mu.Unlock()
	c := x.comments[id]
	if c == nil || c.Repo != repo.FullName() {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	c.Body = in.Body
	c.Edits++
	writeJSON(w, http.StatusOK, &gh.IssueComment{ID: new(c.ID), Body: new(c.Body)})
}

// Deployments returns the Deployments created on repo, oldest first.
func (s *Server) Deployments(r *Repo) []Deployment {
	x := s.extra()
	x.mu.Lock()
	defer x.mu.Unlock()
	out := []Deployment{}
	for _, d := range x.deployments {
		if d.Repo == r.FullName() {
			c := *d
			c.Statuses = append([]DeploymentStatus(nil), d.Statuses...)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Comments returns the comments on pull request (or issue) number of repo,
// oldest first.
func (s *Server) Comments(r *Repo, number int) []Comment {
	x := s.extra()
	x.mu.Lock()
	defer x.mu.Unlock()
	out := []Comment{}
	for _, c := range x.comments {
		if c.Repo == r.FullName() && c.Number == number {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ControlPullRequest is the body of POST /__fake/pull-request (e2e tests
// in a cluster): a pull_request delivery for Repo. ForkOwner set makes the
// head a fork owned by that account (created on first use).
type ControlPullRequest struct {
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	Action    string `json:"action,omitempty"`
	HeadRef   string `json:"headRef,omitempty"`
	HeadSHA   string `json:"headSha,omitempty"`
	ForkOwner string `json:"forkOwner,omitempty"`
}

func (s *Server) previewControlRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /__fake/pull-request", s.controlPullRequest)
	m.HandleFunc("GET /__fake/statuses", func(w http.ResponseWriter, r *http.Request) {
		repo := s.repoNamed(r.URL.Query().Get("repo"))
		if repo == nil {
			writeError(w, http.StatusNotFound, errNoRepo.Error())
			return
		}
		writeJSON(w, http.StatusOK, s.Statuses(repo, r.URL.Query().Get("sha")))
	})
	m.HandleFunc("GET /__fake/deployments", func(w http.ResponseWriter, r *http.Request) {
		repo := s.repoNamed(r.URL.Query().Get("repo"))
		if repo == nil {
			writeError(w, http.StatusNotFound, errNoRepo.Error())
			return
		}
		writeJSON(w, http.StatusOK, s.Deployments(repo))
	})
	m.HandleFunc("GET /__fake/comments", func(w http.ResponseWriter, r *http.Request) {
		repo := s.repoNamed(r.URL.Query().Get("repo"))
		n, _ := strconv.Atoi(r.URL.Query().Get("number"))
		if repo == nil {
			writeError(w, http.StatusNotFound, errNoRepo.Error())
			return
		}
		writeJSON(w, http.StatusOK, s.Comments(repo, n))
	})
}

func (s *Server) repoNamed(full string) *Repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repos[full]
}

func (s *Server) controlPullRequest(w http.ResponseWriter, r *http.Request) {
	var in ControlPullRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return
	}
	base := s.repoNamed(in.Repo)
	if base == nil {
		writeError(w, http.StatusNotFound, errNoRepo.Error()+": "+in.Repo)
		return
	}
	pr := PullRequest{Action: in.Action, Number: in.Number, Base: base, HeadRef: in.HeadRef, HeadSHA: in.HeadSHA}
	if pr.HeadRef == "" {
		pr.HeadRef = "feature"
	}
	if pr.HeadSHA == "" {
		pr.HeadSHA = s.Head(base, pr.HeadRef)
	}
	if pr.HeadSHA == "" {
		// A branch the repo does not have yet: start it from the default
		// branch with one commit of its own, as a pushed PR branch would.
		pr.HeadSHA = s.startBranch(base, pr.HeadRef, in.Number)
	}
	if in.ForkOwner != "" {
		fork := s.repoNamed(in.ForkOwner + "/" + base.Name)
		if fork == nil {
			fork = s.AddFork(base, in.ForkOwner)
		}
		pr.Head = fork
	}
	d, err := s.SendPullRequest(r.Context(), pr)
	res := ControlPushResult{SHA: pr.HeadSHA, DeliveryID: d.ID, StatusCode: d.StatusCode, Response: string(d.ResponseBody)}
	if err != nil {
		res.Error = err.Error()
		writeJSON(w, http.StatusBadGateway, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// startBranch makes branch from the default branch's files plus a marker
// file naming the pull request, so each PR's build is its own.
func (s *Server) startBranch(r *Repo, branch string, number int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	head := s.heads[r.FullName()+"#"+r.DefaultBranch]
	var files map[string][]byte
	if c := s.commits[r.FullName()+"@"+head]; c != nil {
		files = copyFiles(c.Files)
	} else {
		files = map[string][]byte{}
	}
	files[".ployd-pr"] = []byte("pull request " + strconv.Itoa(number) + "\n")
	return s.commitLocked(r, branch, "Pull request "+strconv.Itoa(number), files)
}
