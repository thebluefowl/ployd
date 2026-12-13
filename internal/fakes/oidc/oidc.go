// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package oidc is an in-process fake OpenID Connect provider for tests
// (WP-18a): discovery, JWKS, an authorization endpoint that approves the
// account chosen with SignIn at once, a token endpoint that checks the
// client and the PKCE verifier and returns an RS256 ID token, and userinfo.
package oidc

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// User is an account at the fake provider.
type User struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Groups        []string
}

// Options configures the fake.
type Options struct {
	ClientID     string
	ClientSecret string
	// GroupsClaim names the groups claim (default "groups").
	GroupsClaim string
}

type grant struct {
	user                    User
	nonce, challenge, redir string
	clientID                string
}

// Server is the fake provider. URL is its issuer.
type Server struct {
	URL string

	opts   Options
	srv    *httptest.Server
	key    *rsa.PrivateKey
	signer jose.Signer

	mu        sync.Mutex
	users     map[string]User
	next      string
	codes     map[string]grant
	access    map[string]User
	badSigned bool
	exchanges int
}

// New starts a fake provider.
func New(opts Options) *Server {
	if opts.GroupsClaim == "" {
		opts.GroupsClaim = "groups"
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		panic(err)
	}
	s := &Server{opts: opts, key: key, signer: signer, users: map[string]User{}, codes: map[string]grant{},
		access: map[string]User{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", s.discovery)
	mux.HandleFunc("GET /keys", s.keys)
	mux.HandleFunc("GET /authorize", s.authorize)
	mux.HandleFunc("POST /token", s.token)
	mux.HandleFunc("GET /userinfo", s.userinfo)
	s.srv = httptest.NewServer(mux)
	s.URL = s.srv.URL
	return s
}

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

// AddUser adds (or replaces) an account.
func (s *Server) AddUser(u User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[u.Subject] = u
}

// SignIn makes the next authorization approve subject.
func (s *Server) SignIn(subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = subject
}

// SignWithWrongKey makes the next ID tokens carry a signature the JWKS
// does not verify.
func (s *Server) SignWithWrongKey(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.badSigned = on
}

// Exchanges counts the successful code exchanges.
func (s *Server) Exchanges() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exchanges
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": s.URL, "authorization_endpoint": s.URL + "/authorize", "token_endpoint": s.URL + "/token",
		"jwks_uri": s.URL + "/keys", "userinfo_endpoint": s.URL + "/userinfo",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (s *Server) keys(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &s.key.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig"}}})
}

func random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" || q.Get("client_id") != s.opts.ClientID ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	u, ok := s.users[s.next]
	s.mu.Unlock()
	redir, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || q.Get("redirect_uri") == "" {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	v := redir.Query()
	v.Set("state", q.Get("state"))
	if !ok {
		v.Set("error", "access_denied")
	} else {
		code := random()
		s.mu.Lock()
		s.codes[code] = grant{user: u, nonce: q.Get("nonce"), challenge: q.Get("code_challenge"),
			redir: q.Get("redirect_uri"), clientID: q.Get("client_id")}
		s.mu.Unlock()
		v.Set("code", code)
	}
	redir.RawQuery = v.Encode()
	http.Redirect(w, r, redir.String(), http.StatusFound)
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != s.opts.ClientID || subtle.ConstantTimeCompare([]byte(secret), []byte(s.opts.ClientSecret)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	code := r.PostForm.Get("code")
	s.mu.Lock()
	g, ok := s.codes[code]
	delete(s.codes, code) // single use
	bad := s.badSigned
	s.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || g.redir != r.PostForm.Get("redirect_uri") ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	now := time.Now()
	claims := map[string]any{"iss": s.URL, "sub": g.user.Subject, "aud": g.clientID, "iat": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(), "nonce": g.nonce, "email": g.user.Email,
		"email_verified": g.user.EmailVerified, "name": g.user.Name}
	if g.user.Groups != nil {
		claims[s.opts.GroupsClaim] = g.user.Groups
	}
	payload, _ := json.Marshal(claims)
	signer := s.signer
	if bad {
		other, _ := rsa.GenerateKey(rand.Reader, 2048)
		signer, _ = jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: other, KeyID: "k1"}},
			(&jose.SignerOptions{}).WithType("JWT"))
	}
	obj, err := signer.Sign(payload)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	idToken, _ := obj.CompactSerialize()
	access := random()
	s.mu.Lock()
	s.access[access] = g.user
	s.exchanges++
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 300,
		"id_token": idToken})
}

func (s *Server) userinfo(w http.ResponseWriter, r *http.Request) {
	tok := r.Header.Get("Authorization")
	s.mu.Lock()
	u, ok := s.access[trimBearer(tok)]
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	out := map[string]any{"sub": u.Subject, "email": u.Email, "email_verified": u.EmailVerified, "name": u.Name}
	if u.Groups != nil {
		out[s.opts.GroupsClaim] = u.Groups
	}
	writeJSON(w, http.StatusOK, out)
}

func trimBearer(h string) string {
	const p = "Bearer "
	if len(h) > len(p) && h[:len(p)] == p {
		return h[len(p):]
	}
	return ""
}
