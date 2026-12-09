// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package source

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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
)

// Repo names a repository and the GitHub App installation that can read it.
type Repo struct {
	Owner          string
	Name           string
	InstallationID int64
}

// Token is a short-lived installation token, read-only on one repository.
type Token struct {
	Value     string
	ExpiresAt time.Time
}

// TokenMinter mints installation tokens.
type TokenMinter interface {
	Token(ctx context.Context, repo Repo) (Token, error)
}

// Fetcher downloads the source tarball of one commit.
type Fetcher interface {
	// URL is the tarball's address (passed to the build pod).
	URL(repo Repo, sha string) string
	// Fetch opens the gzip tarball of sha.
	Fetch(ctx context.Context, repo Repo, sha string, token Token) (io.ReadCloser, error)
}

// GitHub mints installation tokens as a GitHub App and fetches tarballs
// from the REST API (GET /repos/{owner}/{repo}/tarball/{sha}).
type GitHub struct {
	APIURL string // e.g. https://api.github.com (no trailing slash needed)
	AppID  int64
	Key    *rsa.PrivateKey
	HTTP   *http.Client
	Now    func() time.Time
}

// ParsePrivateKey reads a GitHub App private key (PKCS#1 or PKCS#8 PEM).
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	b, _ := pem.Decode(pemBytes)
	if b == nil {
		return nil, errors.New("source: GitHub App key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("source: GitHub App key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("source: GitHub App key is not RSA")
	}
	return rk, nil
}

func (g *GitHub) http() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (g *GitHub) base() string { return strings.TrimSuffix(g.APIURL, "/") }

func (g *GitHub) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// appJWT signs the app's RS256 JWT (iss = app id, valid 10 minutes from a
// minute ago, as GitHub recommends).
func (g *GitHub) appJWT() (string, error) {
	enc := base64.RawURLEncoding
	now := g.now()
	claims, err := json.Marshal(map[string]any{
		"iss": strconv.FormatInt(g.AppID, 10),
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	signing := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// Token mints an installation token limited to repo with contents:read.
func (g *GitHub) Token(ctx context.Context, repo Repo) (Token, error) {
	jwt, err := g.appJWT()
	if err != nil {
		return Token{}, err
	}
	base := g.base() + "/"
	c, err := github.NewClient(github.WithHTTPClient(g.http()), github.WithURLs(&base, &base), github.WithAuthToken(jwt))
	if err != nil {
		return Token{}, err
	}
	read := "read"
	tok, _, err := c.Apps.CreateInstallationToken(ctx, repo.InstallationID, &github.InstallationTokenOptions{
		Repositories: []string{repo.Name},
		Permissions:  &github.InstallationPermissions{Contents: &read},
	})
	if err != nil {
		return Token{}, fmt.Errorf("source: installation token for %s/%s: %w", repo.Owner, repo.Name, err)
	}
	return Token{Value: tok.GetToken(), ExpiresAt: tok.GetExpiresAt().Time}, nil
}

// URL is the tarball endpoint of sha.
func (g *GitHub) URL(repo Repo, sha string) string {
	return g.base() + "/repos/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Name) + "/tarball/" + url.PathEscape(sha)
}

// Fetch downloads the tarball of sha, following GitHub's redirect to the
// codeload host.
func (g *GitHub) Fetch(ctx context.Context, repo Repo, sha string, token Token) (io.ReadCloser, error) {
	return FetchURL(ctx, g.http(), g.URL(repo, sha), token.Value)
}

// FetchURL GETs a tarball URL with a token (the build pod uses it too). A
// file:// URL reads a local tarball (local runs and isolation tests).
func FetchURL(ctx context.Context, c *http.Client, u, token string) (io.ReadCloser, error) {
	if p, ok := strings.CutPrefix(u, "file://"); ok {
		return os.Open(p) //nolint:gosec // a local tarball the caller names
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("source: fetching tarball: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("source: fetching tarball: %s", resp.Status)
	}
	return resp.Body, nil
}
