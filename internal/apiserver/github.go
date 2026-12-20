// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	gh "github.com/google/go-github/v93/github"
)

// ErrRepoNotFound means the App's installation cannot see the repository.
var ErrRepoNotFound = errors.New("repository not found through the GitHub App")

// GitHubUser is a signed-in GitHub account.
type GitHubUser struct {
	Login     string
	Name      string
	Email     string // primary verified address, may be empty
	AvatarURL string
	Orgs      []string
}

// GitHubInstallation is an installation of the App.
type GitHubInstallation struct {
	ID          int64
	Account     string
	AccountType string // User or Organization
}

// GitHubRepo is a repository the App can see.
type GitHubRepo struct {
	ID            int64
	Owner         string
	Name          string
	DefaultBranch string
	Private       bool
}

// GitHub is everything ployd-api asks GitHub: as the App (installations,
// repositories, a user's permission on a repository) and as a signed-in
// user (the OAuth web flow, the user and their organisations).
type GitHub interface {
	// App returns the App's slug and where to install it.
	App(ctx context.Context) (slug, installURL string, err error)
	ListInstallations(ctx context.Context) ([]GitHubInstallation, error)
	ListRepos(ctx context.Context, installationID int64) ([]GitHubRepo, error)
	// Repo returns a repository through installationID, or ErrRepoNotFound.
	Repo(ctx context.Context, installationID int64, owner, name string) (GitHubRepo, error)
	// Permission is login's permission on the repository through the
	// installation: admin, maintain, write, triage, read or none.
	Permission(ctx context.Context, installationID int64, owner, name, login string) (string, error)
	// BranchHead is the commit SHA a branch points at.
	BranchHead(ctx context.Context, installationID int64, owner, name, branch string) (string, error)
	// FileContent is a file at ref, or ErrFileNotFound (WP-26).
	FileContent(ctx context.Context, installationID int64, owner, name, ref, path string) ([]byte, error)
	// OpenPullRequest commits one file to a new branch and opens a pull
	// request for it; needs the App's Contents and Pull requests write
	// permissions (WP-26).
	OpenPullRequest(ctx context.Context, installationID int64, owner, name string, in PullRequestSpec) (PullRequestRef, error)

	// AuthorizeURL is where to send the browser to sign in.
	AuthorizeURL(state, redirectURI string) string
	// Exchange trades an OAuth code for a user token.
	Exchange(ctx context.Context, code, redirectURI string) (string, error)
	// User reads the signed-in user and their organisations.
	User(ctx context.Context, userToken string) (GitHubUser, error)
}

// GitHubConfig configures the GitHub client.
type GitHubConfig struct {
	// APIURL is the REST base (https://api.github.com; the fake in tests).
	APIURL string
	// WebURL serves the OAuth web flow and the App install page
	// (https://github.com).
	WebURL        string
	AppID         int64
	PrivateKeyPEM []byte
	ClientID      string
	ClientSecret  string
	HTTPClient    *http.Client
}

type githubClient struct {
	cfg  GitHubConfig
	key  *rsa.PrivateKey
	http *http.Client

	mu     sync.Mutex
	tokens map[int64]installToken
	slug   string
}

type installToken struct {
	token   string
	expires time.Time
}

// NewGitHub returns a GitHub client. A missing private key is allowed (the
// App calls then fail), so the API still starts for sign-in-only setups.
func NewGitHub(cfg GitHubConfig) (GitHub, error) {
	if cfg.APIURL == "" {
		cfg.APIURL = "https://api.github.com"
	}
	if cfg.WebURL == "" {
		cfg.WebURL = "https://github.com"
	}
	cfg.APIURL = strings.TrimRight(cfg.APIURL, "/")
	cfg.WebURL = strings.TrimRight(cfg.WebURL, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
	c := &githubClient{cfg: cfg, http: cfg.HTTPClient, tokens: map[int64]installToken{}}
	if len(cfg.PrivateKeyPEM) > 0 {
		k, err := parseRSAKey(cfg.PrivateKeyPEM)
		if err != nil {
			return nil, err
		}
		c.key = k
	}
	return c, nil
}

func parseRSAKey(b []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("github: private key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github: parse private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github: private key is not RSA")
	}
	return rk, nil
}

// appJWT signs the App's JWT (RS256, 9 minutes, backdated 60 s for clock
// skew), as GitHub documents.
func (c *githubClient) appJWT() (string, error) {
	if c.key == nil || c.cfg.AppID == 0 {
		return "", errors.New("github: the App is not configured (PLOYD_GITHUB_APP_ID, PLOYD_GITHUB_APP_PRIVATE_KEY)")
	}
	now := time.Now()
	enc := base64.RawURLEncoding
	hdr := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(), "iss": strconv.FormatInt(c.cfg.AppID, 10)})
	signing := hdr + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

func (c *githubClient) client(token string) (*gh.Client, error) {
	base := c.cfg.APIURL + "/"
	return gh.NewClient(gh.WithHTTPClient(c.http), gh.WithURLs(&base, &base), gh.WithAuthToken(token))
}

func (c *githubClient) appClient() (*gh.Client, error) {
	j, err := c.appJWT()
	if err != nil {
		return nil, err
	}
	return c.client(j)
}

// installClient returns a client authenticated as an installation, with a
// cached token renewed five minutes before it expires.
func (c *githubClient) installClient(ctx context.Context, id int64) (*gh.Client, error) {
	c.mu.Lock()
	t, ok := c.tokens[id]
	c.mu.Unlock()
	if !ok || time.Until(t.expires) < 5*time.Minute {
		app, err := c.appClient()
		if err != nil {
			return nil, err
		}
		tok, _, err := app.Apps.CreateInstallationToken(ctx, id, nil)
		if err != nil {
			if isStatus(err, http.StatusNotFound) {
				return nil, ErrRepoNotFound
			}
			return nil, fmt.Errorf("github: installation token: %w", err)
		}
		t = installToken{token: tok.GetToken(), expires: tok.GetExpiresAt().Time}
		c.mu.Lock()
		c.tokens[id] = t
		c.mu.Unlock()
	}
	return c.client(t.token)
}

func isStatus(err error, code int) bool {
	var er *gh.ErrorResponse
	return errors.As(err, &er) && er.Response != nil && er.Response.StatusCode == code
}

func (c *githubClient) App(ctx context.Context) (string, string, error) {
	c.mu.Lock()
	slug := c.slug
	c.mu.Unlock()
	if slug == "" {
		app, err := c.appClient()
		if err != nil {
			return "", "", err
		}
		a, _, err := app.Apps.Get(ctx, "")
		if err != nil {
			return "", "", err
		}
		slug = a.GetSlug()
		c.mu.Lock()
		c.slug = slug
		c.mu.Unlock()
	}
	return slug, c.cfg.WebURL + "/apps/" + url.PathEscape(slug) + "/installations/new", nil
}

func (c *githubClient) ListInstallations(ctx context.Context) ([]GitHubInstallation, error) {
	app, err := c.appClient()
	if err != nil {
		return nil, err
	}
	var out []GitHubInstallation
	opts := &gh.ListOptions{PerPage: 100}
	for {
		ins, resp, err := app.Apps.ListInstallations(ctx, opts)
		if err != nil {
			return nil, err
		}
		for _, in := range ins {
			out = append(out, GitHubInstallation{ID: in.GetID(), Account: in.GetAccount().GetLogin(),
				AccountType: in.GetAccount().GetType()})
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}

func repoOf(r *gh.Repository) GitHubRepo {
	return GitHubRepo{ID: r.GetID(), Owner: r.GetOwner().GetLogin(), Name: r.GetName(),
		DefaultBranch: r.GetDefaultBranch(), Private: r.GetPrivate()}
}

func (c *githubClient) ListRepos(ctx context.Context, installationID int64) ([]GitHubRepo, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return nil, err
	}
	var out []GitHubRepo
	opts := &gh.ListOptions{PerPage: 100}
	for {
		rs, resp, err := cl.Apps.ListRepos(ctx, opts)
		if err != nil {
			return nil, err
		}
		for _, r := range rs.Repositories {
			out = append(out, repoOf(r))
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}

func (c *githubClient) Repo(ctx context.Context, installationID int64, owner, name string) (GitHubRepo, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return GitHubRepo{}, err
	}
	r, _, err := cl.Repositories.Get(ctx, owner, name)
	if err != nil {
		if isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusForbidden) {
			return GitHubRepo{}, ErrRepoNotFound
		}
		return GitHubRepo{}, err
	}
	return repoOf(r), nil
}

func (c *githubClient) Permission(ctx context.Context, installationID int64, owner, name, login string) (string, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return "", err
	}
	p, _, err := cl.Repositories.GetPermissionLevel(ctx, owner, name, login)
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return "none", nil
		}
		return "", err
	}
	if p.RoleName != nil && *p.RoleName != "" {
		return p.GetRoleName(), nil
	}
	return p.GetPermission(), nil
}

func (c *githubClient) BranchHead(ctx context.Context, installationID int64, owner, name, branch string) (string, error) {
	cl, err := c.installClient(ctx, installationID)
	if err != nil {
		return "", err
	}
	sha, _, err := cl.Repositories.GetCommitSHA1(ctx, owner, name, "heads/"+branch, "")
	return sha, err
}

func (c *githubClient) AuthorizeURL(state, redirectURI string) string {
	v := url.Values{"client_id": {c.cfg.ClientID}, "redirect_uri": {redirectURI}, "state": {state},
		"scope": {"read:user user:email read:org"}, "allow_signup": {"false"}}
	return c.cfg.WebURL + "/login/oauth/authorize?" + v.Encode()
}

func (c *githubClient) Exchange(ctx context.Context, code, redirectURI string) (string, error) {
	form := url.Values{"client_id": {c.cfg.ClientID}, "client_secret": {c.cfg.ClientSecret},
		"code": {code}, "redirect_uri": {redirectURI}}
	//nolint:gosec // WebURL is operator configuration (GitHub or GHES), not request input
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.WebURL+"/login/oauth/access_token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req) //nolint:gosec // see above
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return "", fmt.Errorf("github: token exchange: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("github: token exchange refused: %s %s", out.Error, out.Description)
	}
	return out.AccessToken, nil
}

func (c *githubClient) User(ctx context.Context, token string) (GitHubUser, error) {
	cl, err := c.client(token)
	if err != nil {
		return GitHubUser{}, err
	}
	u, _, err := cl.Users.Get(ctx, "")
	if err != nil {
		return GitHubUser{}, err
	}
	out := GitHubUser{Login: u.GetLogin(), Name: u.GetName(), Email: u.GetEmail(), AvatarURL: u.GetAvatarURL()}
	if out.Email == "" {
		if es, _, err := cl.Users.ListEmails(ctx, &gh.ListOptions{PerPage: 100}); err == nil {
			for _, e := range es {
				if e.GetPrimary() && e.GetVerified() {
					out.Email = e.GetEmail()
				}
			}
		}
	}
	opts := &gh.ListOptions{PerPage: 100}
	for {
		orgs, resp, err := cl.Organizations.List(ctx, "", opts)
		if err != nil {
			return GitHubUser{}, fmt.Errorf("github: list organisations: %w", err)
		}
		for _, o := range orgs {
			out.Orgs = append(out.Orgs, o.GetLogin())
		}
		if resp.NextPage == 0 {
			return out, nil
		}
		opts.Page = resp.NextPage
	}
}
