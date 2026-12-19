// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package sse serves ployd-api's two server-sent event streams (WP-03 c):
// GET /builds/{build}/logs, a proxy of ployd-build's log endpoint, and
// GET /events/stream, the events table followed live through NOTIFY
// ployd_events. Both resume with Last-Event-ID and show only what the
// caller may `view`.
//
// The API server wires it as
//
//	h := sse.New(sse.Config{Store: store, Caller: callerGrants})
//	// in its ServerInterface implementation:
//	func (s *Server) StreamBuildLogs(w, r, build, params) { h.StreamBuildLogs(w, r, build, params) }
//	func (s *Server) StreamEvents(w, r, params)           { h.StreamEvents(w, r, params) }
package sse

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
)

// Grant is one team membership of the caller: the permissions its role
// holds and the projects it is limited to (empty: every project).
type Grant struct {
	TeamID      string
	Permissions []authz.Permission
	ProjectIDs  []string
}

// CallerFunc returns the signed-in caller's grants. An error means the
// request is not authenticated (401). A platform admin is given a grant
// with view on every team.
type CallerFunc func(r *http.Request) ([]Grant, error)

// DefaultBuilderURL is ployd-build's in-cluster address.
const DefaultBuilderURL = "http://ployd-build.ployd-system:8080"

// Config configures a Handler.
type Config struct {
	Store  *db.Store  // required
	Caller CallerFunc // required
	// BuilderURL is ployd-build's base URL; default PLOYD_BUILDER_URL or
	// DefaultBuilderURL. Logs come from GET {BuilderURL}/builds/{id}/logs?follow=1.
	BuilderURL string
	// Client calls the builder; default has no overall timeout (streams).
	Client *http.Client
	// Heartbeat is the interval of SSE comment lines that keep proxies
	// from closing an idle stream (default 15 s).
	Heartbeat time.Duration
	// Poll is how often a stream re-checks Postgres without a NOTIFY
	// (queued build waiting to start; missed notifications). Default 5 s.
	Poll time.Duration
	// Settle is how long an event stays in the stream's re-read window, so a
	// row committed after a higher seq is still delivered (default 10 s).
	Settle time.Duration
	Logger *slog.Logger
}

// Handler serves the SSE endpoints. Methods match the generated
// apiv1.ServerInterface signatures.
type Handler struct {
	cfg Config
	log *slog.Logger
	hub *hub
}

// New returns a Handler. The NOTIFY listener starts with the first event
// stream; Close stops it.
func New(cfg Config) *Handler {
	if cfg.BuilderURL == "" {
		cfg.BuilderURL = os.Getenv("PLOYD_BUILDER_URL")
	}
	if cfg.BuilderURL == "" {
		cfg.BuilderURL = DefaultBuilderURL
	}
	cfg.BuilderURL = strings.TrimRight(cfg.BuilderURL, "/")
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 15 * time.Second
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 5 * time.Second
	}
	if cfg.Settle <= 0 {
		cfg.Settle = 10 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	log := cfg.Logger.With("component", "sse")
	return &Handler{cfg: cfg, log: log, hub: newHub(cfg.Store, log)}
}

// Close stops the NOTIFY listener. Open streams end with their requests.
func (h *Handler) Close() { h.hub.close() }

// canView reports whether grants allow `view` on teamID, and on projectID
// when it is not empty.
func canView(grants []Grant, teamID, projectID string) bool {
	for _, g := range grants {
		if g.TeamID == teamID && authz.Allow(g.Permissions, g.ProjectIDs, authz.View, projectID) {
			return true
		}
	}
	return false
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// stream is an open SSE response.
type stream struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func startStream(w http.ResponseWriter) *stream {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // the server's WriteTimeout must not cut a stream
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	s := &stream{w: w, rc: rc}
	_ = s.flush()
	return s
}

func (s *stream) flush() error { return s.rc.Flush() }

// event writes one SSE event; data is JSON on a single line.
func (s *stream) event(id, name string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var sb strings.Builder
	if id != "" {
		fmt.Fprintf(&sb, "id: %s\n", id)
	}
	if name != "" {
		fmt.Fprintf(&sb, "event: %s\n", name)
	}
	fmt.Fprintf(&sb, "data: %s\n\n", b)
	if _, err := s.w.Write([]byte(sb.String())); err != nil {
		return err
	}
	return s.flush()
}

func (s *stream) comment(text string) error {
	if _, err := fmt.Fprintf(s.w, ": %s\n\n", text); err != nil {
		return err
	}
	return s.flush()
}

// retry tells the client how long to wait before reconnecting.
func (s *stream) retry(d time.Duration) error {
	if _, err := fmt.Fprintf(s.w, "retry: %d\n\n", d.Milliseconds()); err != nil {
		return err
	}
	return s.flush()
}

// hub holds one LISTEN connection and wakes every event stream on each
// NOTIFY ployd_events.
type hub struct {
	store *db.Store
	log   *slog.Logger

	mu      sync.Mutex
	subs    map[chan struct{}]struct{}
	cancel  context.CancelFunc
	started bool
}

func newHub(store *db.Store, log *slog.Logger) *hub {
	return &hub{store: store, log: log, subs: map[chan struct{}]struct{}{}}
}

func (h *hub) subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	if !h.started {
		h.started = true
		ctx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		go h.run(ctx)
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *hub) wake() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (h *hub) run(ctx context.Context) {
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := h.store.ListenEvents(ctx, func() {
			backoff = 500 * time.Millisecond
			h.wake()
		}, func(string) error { h.wake(); return nil })
		if ctx.Err() != nil {
			return
		}
		h.log.Warn("events listener stopped; retrying", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
}
