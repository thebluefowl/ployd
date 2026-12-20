// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package github

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"time"
)

// Permission levels as GitHub's "get repository permissions for a user"
// endpoint reports them.
const (
	PermAdmin    = "admin"
	PermMaintain = "maintain"
	PermWrite    = "write"
	PermTriage   = "triage"
	PermRead     = "read"
	PermNone     = "none"
)

// Options configures a fake. Zero values get sensible defaults.
type Options struct {
	// AppID is the GitHub App's ID. Default 1001.
	AppID int64
	// AppSlug is the app's slug. Default "ployd-test".
	AppSlug string
	// WebhookURL receives webhook deliveries. It can be set later with
	// SetWebhook.
	WebhookURL string
	// WebhookSecret signs deliveries (X-Hub-Signature-256).
	WebhookSecret string
	// Now is the clock; default time.Now. Tests that check token expiry
	// can pass a controllable clock.
	Now func() time.Time
	// HTTPClient sends webhook deliveries. Default http.DefaultClient
	// with a 10s timeout.
	HTTPClient *http.Client
	// PrivateKey is the app's key. Default: a fresh 2048-bit key. A
	// long-running fake (cmd/fake-github) shares it with the code under
	// test through a Kubernetes Secret.
	PrivateKey *rsa.PrivateKey
	// Listener serves the fake. Default: a loopback port.
	Listener net.Listener
	// OAuthClientID and OAuthClientSecret are the OAuth app credentials
	// /login/oauth/access_token accepts. Empty means any client.
	OAuthClientID     string
	OAuthClientSecret string
	// Control mounts the /__fake/* control endpoints (see control.go).
	Control bool
}

// Repo is a repository known to the fake.
type Repo struct {
	ID            int64
	Owner         string
	Name          string
	Private       bool
	DefaultBranch string
	// Fork is true for a repository created with AddFork.
	Fork bool
	// Parent is the repository a fork was made from.
	Parent *Repo
}

// FullName is "owner/name".
func (r *Repo) FullName() string { return r.Owner + "/" + r.Name }

// Installation is the app installed on an account for some repositories.
type Installation struct {
	ID      int64
	Account string
	Repos   []*Repo
}

// Status is a commit status the code under test created.
type Status struct {
	ID          int64
	SHA         string
	State       string
	Context     string
	Description string
	TargetURL   string
	CreatedAt   time.Time
}

// CheckRun is a check run the code under test created or updated.
type CheckRun struct {
	ID          int64
	Repo        string
	HeadSHA     string
	Name        string
	Status      string
	Conclusion  string
	DetailsURL  string
	ExternalID  string
	Title       string
	Summary     string
	StartedAt   *time.Time
	CompletedAt *time.Time
}

type token struct {
	installationID int64
	expiresAt      time.Time
}

// Server is the fake GitHub. It serves the REST API at URL and sends
// webhooks to the configured receiver.
type Server struct {
	// URL is the REST API base, e.g. http://127.0.0.1:1234. Point a
	// go-github client's BaseURL at URL + "/".
	URL string

	appID   int64
	appSlug string
	key     *rsa.PrivateKey
	now     func() time.Time
	client  *http.Client
	srv     *httptest.Server

	mu            sync.Mutex
	webhookURL    string
	webhookSecret string
	nextID        int64
	repos         map[string]*Repo // by full name
	installations map[int64]*Installation
	perms         map[string]map[string]string // full name -> login -> permission
	tokens        map[string]token
	statuses      map[string][]*Status // full name + "@" + sha
	checkRuns     map[int64]*CheckRun
	deliveries    []Delivery

	// Repository content (content.go).
	commits   map[string]*Commit // full name + "@" + sha
	heads     map[string]string  // full name + "#" + branch -> sha
	pushed    map[string]string  // full name + "#" + branch -> last pushed sha
	downloads map[string]download
	pulls     map[string][]*Pull // full name -> pull requests opened through the API (pulls.go)

	// OAuth users (oauth.go).
	oauthClientID     string
	oauthClientSecret string
	users             map[string]*User
	oauthUser         string
	codes             map[string]oauthCode
	userTokens        map[string]string // token -> login
	control           bool

	// Deployments and comments (deployments.go).
	ext extra
}

// New starts a fake GitHub on a loopback port. Call Close when done.
func New(opts Options) *Server {
	if opts.AppID == 0 {
		opts.AppID = 1001
	}
	if opts.AppSlug == "" {
		opts.AppSlug = "ployd-test"
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	key := opts.PrivateKey
	if key == nil {
		var err error
		key, err = rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(fmt.Sprintf("fake github: generating app key: %v", err))
		}
	}
	s := &Server{
		appID:         opts.AppID,
		appSlug:       opts.AppSlug,
		key:           key,
		now:           opts.Now,
		client:        opts.HTTPClient,
		webhookURL:    opts.WebhookURL,
		webhookSecret: opts.WebhookSecret,
		nextID:        100,
		repos:         map[string]*Repo{},
		installations: map[int64]*Installation{},
		perms:         map[string]map[string]string{},
		tokens:        map[string]token{},
		statuses:      map[string][]*Status{},
		checkRuns:     map[int64]*CheckRun{},

		commits:           map[string]*Commit{},
		heads:             map[string]string{},
		pushed:            map[string]string{},
		downloads:         map[string]download{},
		pulls:             map[string][]*Pull{},
		oauthClientID:     opts.OAuthClientID,
		oauthClientSecret: opts.OAuthClientSecret,
		users:             map[string]*User{},
		codes:             map[string]oauthCode{},
		userTokens:        map[string]string{},
		control:           opts.Control,
	}
	s.srv = httptest.NewUnstartedServer(s.routes())
	if opts.Listener != nil {
		_ = s.srv.Listener.Close()
		s.srv.Listener = opts.Listener
	}
	s.srv.Start()
	s.URL = s.srv.URL
	return s
}

// Close shuts the server down.
func (s *Server) Close() { s.srv.Close() }

// AppID is the fake app's ID.
func (s *Server) AppID() int64 { return s.appID }

// PrivateKey is the app's private key, for code under test that signs its
// own JWT.
func (s *Server) PrivateKey() *rsa.PrivateKey { return s.key }

// PrivateKeyPEM is the app's private key as GitHub hands it out (PKCS#1 PEM).
func (s *Server) PrivateKeyPEM() []byte { return encodePrivateKeyPEM(s.key) }

// AppJWT returns a valid app JWT, for tests that do not exercise signing.
func (s *Server) AppJWT() string {
	t, err := SignAppJWT(s.key, s.appID, s.now())
	if err != nil {
		panic(err)
	}
	return t
}

// SetWebhook changes where deliveries go and the secret that signs them.
func (s *Server) SetWebhook(url, secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webhookURL, s.webhookSecret = url, secret
}

func (s *Server) id() int64 {
	s.nextID++
	return s.nextID
}

// AddRepo creates a public repository with default branch "main". The owner
// gets admin permission on it.
func (s *Server) AddRepo(owner, name string) *Repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &Repo{ID: s.id(), Owner: owner, Name: name, DefaultBranch: "main"}
	s.repos[r.FullName()] = r
	s.perms[r.FullName()] = map[string]string{owner: PermAdmin}
	return r
}

// AddFork creates owner's fork of parent. The fork's owner has admin on the
// fork and no permission on the parent unless SetPermission says otherwise.
func (s *Server) AddFork(parent *Repo, owner string) *Repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &Repo{ID: s.id(), Owner: owner, Name: parent.Name, DefaultBranch: parent.DefaultBranch, Fork: true, Parent: parent}
	s.repos[r.FullName()] = r
	s.perms[r.FullName()] = map[string]string{owner: PermAdmin}
	return r
}

// SetPrivate marks a repository private or public.
func (s *Server) SetPrivate(r *Repo, private bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.Private = private
}

// SetPermission sets login's permission on repo (PermAdmin ... PermNone).
func (s *Server) SetPermission(r *Repo, login, perm string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.perms[r.FullName()][login] = perm
}

// AddInstallation installs the app on account for the given repositories.
func (s *Server) AddInstallation(account string, repos ...*Repo) *Installation {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := &Installation{ID: s.id(), Account: account, Repos: repos}
	s.installations[in.ID] = in
	return in
}

// RemoveInstallation uninstalls the app. Tokens issued for it stop working.
func (s *Server) RemoveInstallation(in *Installation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.installations, in.ID)
	for k, t := range s.tokens {
		if t.installationID == in.ID {
			delete(s.tokens, k)
		}
	}
}

// Statuses returns the commit statuses created for repo at sha, oldest first.
func (s *Server) Statuses(r *Repo, sha string) []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Status{}
	for _, st := range s.statuses[r.FullName()+"@"+sha] {
		out = append(out, *st)
	}
	return out
}

// CheckRuns returns the check runs for repo at sha, in creation order.
func (s *Server) CheckRuns(r *Repo, sha string) []CheckRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []CheckRun{}
	for _, c := range s.checkRuns {
		if c.Repo == r.FullName() && c.HeadSHA == sha {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Deliveries returns every webhook delivery attempted, oldest first.
func (s *Server) Deliveries() []Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Delivery(nil), s.deliveries...)
}

// RandomSHA returns a random 40-character commit SHA.
func RandomSHA() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// installationFor finds the installation that covers repo. Caller holds mu.
func (s *Server) installationFor(fullName string) *Installation {
	ids := make([]int64, 0, len(s.installations))
	for id := range s.installations {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		for _, r := range s.installations[id].Repos {
			if r.FullName() == fullName {
				return s.installations[id]
			}
		}
	}
	return nil
}
