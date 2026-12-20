// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package apiserver implements ployd-api's REST API (contracts/openapi.yaml,
// the generated internal/api/v1 ServerInterface over net/http): sign-in
// with GitHub and its rules, the GitHub App and its webhooks, projects, env
// vars, builds, environments, releases and rollback (WP-03 a and b).
//
// Every operation is guarded in one place (guard.go) from the operation's
// own x-ployd-phase and x-ployd-permission in the embedded spec: Phase 2+
// operations answer 501, public ones skip authentication, and team
// permissions are checked against the caller's role (internal/authz) on
// the team that owns the target, after resolving the target from the path
// (and, for env-dependent permissions, from the body).
//
// Build log and event streams (WP-03 c) are not here: they are a Streams
// value given in Config.
package apiserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/thebluefowl/ployd/internal/alerting"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/domains"
	"github.com/thebluefowl/ployd/internal/metricsq"
	"github.com/thebluefowl/ployd/internal/oidc"
	"github.com/thebluefowl/ployd/internal/previews"
	"github.com/thebluefowl/ployd/internal/runtimelogs"
)

// BasePath is where the API is served (openapi.yaml servers).
const BasePath = "/api/v1"

// Streams serves the SSE operations (WP-03 c, internal/apiserver/sse).
// The guard has already authenticated the caller (CallerFrom) and checked
// `view` on the build's project, or on the team/project query of the event
// stream, before these are called.
type Streams interface {
	StreamBuildLogs(w http.ResponseWriter, r *http.Request, build apiv1.BuildId, params apiv1.StreamBuildLogsParams)
	StreamEvents(w http.ResponseWriter, r *http.Request, params apiv1.StreamEventsParams)
}

// Config is what the server needs.
type Config struct {
	Store   *db.Store
	GitHub  GitHub
	Install InstallConfig
	// Streams serves build logs and events; nil answers 501.
	Streams Streams
	// Logs reads an environment's runtime logs (WP-20 a); nil answers 501.
	Logs runtimelogs.Source
	// Metrics reads an environment's metrics (WP-20 b); nil answers 501.
	Metrics metricsq.Source
	// QuotaUsed returns the status.used of a team namespace's
	// ResourceQuotas (requests.storage, pods) for the usage page (WP-22);
	// nil leaves storage and pods unavailable.
	QuotaUsed func(ctx context.Context, namespace string) (map[string]string, error)
	// Alerts receives Prometheus's alerts at alerting.ReceiverPath; nil
	// leaves the path unserved. EmailChannels: the install has a mail server.
	Alerts        http.Handler
	EmailChannels bool
	// Jobs runs a job now (runJob); nil answers 501. The scheduler itself
	// runs beside the server (cmd/ployd-api, internal/jobs).
	Jobs JobRunner
	// Workflows is the workflow engine (WP-25 a); nil answers 501 to
	// webhook deliveries, runs and workflow writes.
	Workflows WorkflowEngine
	// OIDC is the OpenID Connect provider people may sign in with beside
	// GitHub (WP-18a); nil turns OIDC sign-in off.
	OIDC *oidc.Provider
	// PublicURL is where the API (and dashboard) are reached, e.g.
	// https://ployd.example.com; the OAuth callback is PublicURL +
	// /api/v1/auth/github/callback.
	PublicURL string
	// WebhookSecret checks GitHub webhook signatures; empty refuses every
	// delivery.
	WebhookSecret string
	// InsecureCookies drops the Secure attribute (plain-HTTP dev only).
	InsecureCookies bool
	// SessionTTL is how long an idle session lasts (default 14 days).
	SessionTTL time.Duration
	Logger     *slog.Logger
	// Now is the clock (tests).
	Now func() time.Time
	// Signer signs preview access tokens and share links; nil loads the
	// install's key from Postgres on first use (internal/previews).
	Signer *previews.Signer
	// DomainTarget is where custom domains must point (WP-17);
	// DomainResolver answers the DNS check (nil: the system resolver).
	DomainTarget   domains.TargetConfig
	DomainResolver domains.Resolver
}

// Server implements apiv1.ServerInterface.
type Server struct {
	cfg   Config
	store *db.Store
	gh    GitHub
	log   *slog.Logger
	now   func() time.Time
	ops   map[string]opInfo // by "METHOD /api/v1/path"

	signerMu sync.Mutex
	// domains is the custom-domain DNS checker (WP-17).
	domains *domains.Checker
}

var _ apiv1.ServerInterface = (*Server)(nil)

// New checks cfg and returns a server.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("apiserver: Store is required")
	}
	if cfg.GitHub == nil {
		return nil, errors.New("apiserver: GitHub is required")
	}
	if cfg.Install == nil {
		return nil, errors.New("apiserver: Install is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 14 * 24 * time.Hour
	}
	ops, err := loadOps()
	if err != nil {
		return nil, err
	}
	return &Server{cfg: cfg, store: cfg.Store, gh: cfg.GitHub, log: cfg.Logger, now: cfg.Now, ops: ops,
		domains: newDomainChecker(cfg)}, nil
}

// Handler returns the API under BasePath. Anything else under BasePath
// that matches no operation is a 404 with the standard error body.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(BasePath+"/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such operation")
	})
	// Not an API operation: the browser hop that gives a team member's
	// browser access to a protected preview (EdgeSettings.auth_url).
	mux.HandleFunc("GET "+EdgeAuthPath, s.edgeAuth)
	// hooks.<main domain>/w/<id>: the same delivery as POST /api/v1/hooks/<id>.
	mux.HandleFunc("POST "+HookPath+"{id}", func(w http.ResponseWriter, r *http.Request) {
		s.ReceiveWorkflowHook(w, r, r.PathValue("id"))
	})
	if s.cfg.Alerts != nil {
		// Prometheus's Alertmanager client (WP-20 b); it checks its own token.
		mux.Handle("POST "+alerting.ReceiverPath, s.cfg.Alerts)
	}
	return apiv1.HandlerWithOptions(s, apiv1.StdHTTPServerOptions{
		BaseURL:    BasePath,
		BaseRouter: &guardedMux{mux: mux, s: s},
		ErrorHandlerFunc: func(w http.ResponseWriter, _ *http.Request, err error) {
			var he *apiv1.RequiredHeaderError
			if errors.As(err, &he) && he.ParamName == "X-Hub-Signature-256" {
				// An unsigned webhook is unauthenticated, not malformed.
				writeError(w, http.StatusUnauthorized, "unauthorized", "missing webhook signature")
				return
			}
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		},
	})
}

// Store is the server's store (for wiring the stream packages).
func (s *Server) Store() *db.Store { return s.store }
