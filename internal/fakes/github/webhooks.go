// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	gh "github.com/google/go-github/v93/github"
)

// Delivery is one webhook delivery attempt.
type Delivery struct {
	// ID is the X-GitHub-Delivery GUID.
	ID string
	// Event is the X-GitHub-Event name, e.g. "push".
	Event string
	// Body is the exact JSON that was signed and sent.
	Body []byte
	// Signature is the X-Hub-Signature-256 header value.
	Signature string
	// StatusCode is the receiver's response code (0 if the request failed).
	StatusCode int
	// ResponseBody is what the receiver answered.
	ResponseBody []byte
}

// Sign returns the X-Hub-Signature-256 value GitHub would send for body.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Push describes a push event. Zero values get defaults: Ref is the default
// branch, After a random SHA, Before the zero SHA (a new branch), Pusher the
// repository owner.
type Push struct {
	Repo    *Repo
	Ref     string
	Before  string
	After   string
	Message string
	Pusher  string
	// Deleted marks a branch deletion (After is then the zero SHA).
	Deleted bool
}

// PullRequest describes a pull_request event. Head is the repository the
// branch lives in: the base repository itself, or a fork from AddFork.
type PullRequest struct {
	// Action is opened, synchronize, reopened, closed, ready_for_review...
	// Default "opened".
	Action string
	Number int
	// Base is the repository the PR is opened against.
	Base    *Repo
	BaseRef string // default Base.DefaultBranch
	// Head is the repository holding the branch; nil means Base.
	Head    *Repo
	HeadRef string // default "feature"
	HeadSHA string // default random
	// Author is the PR's author; default Head's owner.
	Author string
	Draft  bool
	Merged bool
	Title  string
}

const zeroSHA = "0000000000000000000000000000000000000000"

func (s *Server) installationRef(fullName string) *gh.Installation {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in := s.installationFor(fullName); in != nil {
		return &gh.Installation{ID: new(in.ID), NodeID: new("I_" + strconv.FormatInt(in.ID, 10))}
	}
	return nil
}

func (s *Server) user(login string) *gh.User {
	return &gh.User{Login: new(login), ID: new(userID(login)), Type: new("User")}
}

// SendPush delivers a push event for p.Repo.
func (s *Server) SendPush(ctx context.Context, p Push) (Delivery, error) {
	if p.Repo == nil {
		return Delivery{}, errors.New("fake github: Push.Repo is required")
	}
	if p.Ref == "" {
		p.Ref = "refs/heads/" + p.Repo.DefaultBranch
	}
	if p.Before == "" {
		p.Before = zeroSHA
	}
	if p.Deleted {
		p.After = zeroSHA
	} else if p.After == "" {
		p.After = RandomSHA()
	}
	if p.Message == "" {
		p.Message = "Update"
	}
	if p.Pusher == "" {
		p.Pusher = p.Repo.Owner
	}
	now := gh.Timestamp{Time: s.now().UTC()}
	ev := &gh.PushEvent{
		Ref:          new(p.Ref),
		Before:       new(p.Before),
		After:        new(p.After),
		Created:      new(p.Before == zeroSHA && !p.Deleted),
		Deleted:      new(p.Deleted),
		Forced:       new(false),
		Compare:      new(s.URL + "/" + p.Repo.FullName() + "/compare/" + p.Before[:12] + "..." + p.After[:12]),
		Pusher:       &gh.CommitAuthor{Name: new(p.Pusher), Email: new(p.Pusher + "@users.noreply.github.com"), Login: new(p.Pusher)},
		Sender:       s.user(p.Pusher),
		Installation: s.installationRef(p.Repo.FullName()),
		Repo:         s.pushRepo(p.Repo),
	}
	if !p.Deleted {
		commit := &gh.HeadCommit{
			ID:        new(p.After),
			TreeID:    new(RandomSHA()),
			Message:   new(p.Message),
			Timestamp: &now,
			Author:    &gh.CommitAuthor{Name: new(p.Pusher), Email: new(p.Pusher + "@users.noreply.github.com")},
			Distinct:  new(true),
		}
		ev.HeadCommit = commit
		ev.Commits = []*gh.HeadCommit{commit}
	}
	return s.deliver(ctx, "push", ev)
}

func (s *Server) pushRepo(r *Repo) *gh.PushEventRepository {
	s.mu.Lock()
	defer s.mu.Unlock()
	full := s.repoJSON(r)
	return &gh.PushEventRepository{
		ID:            full.ID,
		NodeID:        full.NodeID,
		Name:          full.Name,
		FullName:      full.FullName,
		Owner:         full.Owner,
		Private:       full.Private,
		Fork:          full.Fork,
		DefaultBranch: full.DefaultBranch,
		MasterBranch:  full.DefaultBranch,
		HTMLURL:       full.HTMLURL,
		CloneURL:      full.CloneURL,
		URL:           full.HTMLURL,
	}
}

// SendPullRequest delivers a pull_request event. For a PR from a fork, pass
// the fork (from AddFork) as Head.
func (s *Server) SendPullRequest(ctx context.Context, p PullRequest) (Delivery, error) {
	if p.Base == nil {
		return Delivery{}, errors.New("fake github: PullRequest.Base is required")
	}
	if p.Number == 0 {
		return Delivery{}, errors.New("fake github: PullRequest.Number is required")
	}
	if p.Head == nil {
		p.Head = p.Base
	}
	if p.Action == "" {
		p.Action = "opened"
	}
	if p.BaseRef == "" {
		p.BaseRef = p.Base.DefaultBranch
	}
	if p.HeadRef == "" {
		p.HeadRef = "feature"
	}
	if p.HeadSHA == "" {
		p.HeadSHA = RandomSHA()
	}
	if p.Author == "" {
		p.Author = p.Head.Owner
	}
	if p.Title == "" {
		p.Title = "Change " + p.HeadRef
	}
	state := "open"
	if p.Action == "closed" {
		state = "closed"
	}
	s.mu.Lock()
	baseJSON, headJSON := s.repoJSON(p.Base), s.repoJSON(p.Head)
	s.mu.Unlock()
	author := s.user(p.Author)
	// GitHub's author_association: OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR,
	// FIRST_TIME_CONTRIBUTOR, NONE. The fake derives it from permissions.
	assoc := s.association(p.Base, p.Author)
	pr := &gh.PullRequest{
		ID:     new(p.Base.ID*10_000 + int64(p.Number)),
		Number: new(p.Number),
		State:  new(state),
		Title:  new(p.Title),
		Draft:  new(p.Draft),
		Merged: new(p.Merged),
		User:   author,
		// Webhook payloads still carry author_association; only the Events
		// API dropped it. Ployd decides fork trust from repo permissions.
		AuthorAssociation: new(assoc), //nolint:staticcheck // see above
		HTMLURL:           new(fmt.Sprintf("%s/%s/pull/%d", s.URL, p.Base.FullName(), p.Number)),
		Head: &gh.PullRequestBranch{
			Label: new(p.Head.Owner + ":" + p.HeadRef),
			Ref:   new(p.HeadRef),
			SHA:   new(p.HeadSHA),
			Repo:  headJSON,
			User:  s.user(p.Head.Owner),
		},
		Base: &gh.PullRequestBranch{
			Label: new(p.Base.Owner + ":" + p.BaseRef),
			Ref:   new(p.BaseRef),
			SHA:   new(RandomSHA()),
			Repo:  baseJSON,
			User:  s.user(p.Base.Owner),
		},
	}
	ev := &gh.PullRequestEvent{
		Action:       new(p.Action),
		Number:       new(p.Number),
		PullRequest:  pr,
		Repo:         baseJSON,
		Sender:       author,
		Installation: s.installationRef(p.Base.FullName()),
	}
	return s.deliver(ctx, "pull_request", ev)
}

func (s *Server) association(base *Repo, login string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if login == base.Owner {
		return "OWNER"
	}
	switch s.perms[base.FullName()][login] {
	case PermAdmin, PermMaintain, PermWrite, PermTriage:
		return "COLLABORATOR"
	}
	return "CONTRIBUTOR"
}

// SendInstallation delivers an installation event (action "created",
// "deleted", "suspend", "unsuspend").
func (s *Server) SendInstallation(ctx context.Context, in *Installation, action string) (Delivery, error) {
	s.mu.Lock()
	inst := s.installationJSON(in)
	repos := []*gh.Repository{}
	for _, r := range in.Repos {
		repos = append(repos, &gh.Repository{
			ID: new(r.ID), Name: new(r.Name), FullName: new(r.FullName()), Private: new(r.Private),
		})
	}
	s.mu.Unlock()
	ev := &gh.InstallationEvent{
		Action:       new(action),
		Installation: inst,
		Repositories: repos,
		Sender:       s.user(in.Account),
	}
	return s.deliver(ctx, "installation", ev)
}

// SendInstallationRepositories delivers an installation_repositories event
// after the repositories an installation covers changed. It also updates
// the installation.
func (s *Server) SendInstallationRepositories(ctx context.Context, in *Installation, added, removed []*Repo) (Delivery, error) {
	s.mu.Lock()
	keep := []*Repo{}
	gone := map[string]bool{}
	for _, r := range removed {
		gone[r.FullName()] = true
	}
	for _, r := range in.Repos {
		if !gone[r.FullName()] {
			keep = append(keep, r)
		}
	}
	in.Repos = append(keep, added...)
	inst := s.installationJSON(in)
	s.mu.Unlock()
	list := func(rs []*Repo) []*gh.Repository {
		out := []*gh.Repository{}
		for _, r := range rs {
			out = append(out, &gh.Repository{ID: new(r.ID), Name: new(r.Name), FullName: new(r.FullName()), Private: new(r.Private)})
		}
		return out
	}
	action := "added"
	if len(added) == 0 {
		action = "removed"
	}
	ev := &gh.InstallationRepositoriesEvent{
		Action:              new(action),
		RepositorySelection: new("selected"),
		RepositoriesAdded:   list(added),
		RepositoriesRemoved: list(removed),
		Installation:        inst,
		Sender:              s.user(in.Account),
	}
	return s.deliver(ctx, "installation_repositories", ev)
}

func (s *Server) deliver(ctx context.Context, event string, payload any) (Delivery, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return Delivery{}, err
	}
	s.mu.Lock()
	url, secret := s.webhookURL, s.webhookSecret
	s.mu.Unlock()
	d := Delivery{ID: guid(), Event: event, Body: body, Signature: Sign(secret, body)}
	defer func() {
		s.mu.Lock()
		s.deliveries = append(s.deliveries, d)
		s.mu.Unlock()
	}()
	if url == "" {
		return d, errors.New("fake github: no webhook URL set")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return d, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "GitHub-Hookshot/fake")
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", d.ID)
	req.Header.Set("X-GitHub-Hook-ID", "1")
	req.Header.Set("X-GitHub-Hook-Installation-Target-Type", "integration")
	req.Header.Set("X-GitHub-Hook-Installation-Target-ID", strconv.FormatInt(s.appID, 10))
	if secret != "" {
		req.Header.Set("X-Hub-Signature-256", d.Signature)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return d, err
	}
	defer resp.Body.Close()
	d.StatusCode = resp.StatusCode
	d.ResponseBody, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return d, fmt.Errorf("fake github: receiver answered %d: %s", resp.StatusCode, strings.TrimSpace(string(d.ResponseBody)))
	}
	return d, nil
}

func guid() string {
	h := randomHex(16)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
