// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package scheduler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"time"

	"github.com/thebluefowl/ployd/internal/build/objstore"
	"github.com/thebluefowl/ployd/internal/db"
)

var buildIDRe = regexp.MustCompile(`^bld_[0-9a-z]{26}$`)

// Handler serves /healthz, /readyz and GET /builds/{id}/logs[?follow=1]:
// the build log as plain text, chunked; with follow=1 the response stays
// open until the build's log ends. A running build's log comes from the
// replica running it (proxied when that is another replica); a finished
// one from object storage (logs/<build-id>.txt). Values of build-time
// secrets are masked.
func (s *Scheduler) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	m.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.Store.Pool.Ping(ctx); err != nil {
			http.Error(w, "database: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	m.HandleFunc("GET /builds/{id}/logs", s.serveLogs)
	return m
}

func (s *Scheduler) serveLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !buildIDRe.MatchString(id) {
		http.Error(w, "bad build id", http.StatusBadRequest)
		return
	}
	follow := r.URL.Query().Get("follow") == "1" || r.URL.Query().Get("follow") == "true"
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	header := func() {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	if buf, ok := s.Hub.Get(id); ok {
		header()
		w.WriteHeader(http.StatusOK)
		flush()
		_ = buf.Follow(r.Context(), w, follow, flush)
		return
	}
	job, err := s.Store.Builds.GetJob(r.Context(), id)
	if errors.Is(err, db.ErrNotFound) {
		http.Error(w, "no such build", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	switch job.Status {
	case "running":
		if job.ClaimedBy != nil && *job.ClaimedBy != s.cfg.Owner && r.Header.Get("X-Ployd-Proxied") == "" {
			u := &url.URL{Scheme: "http", Host: *job.ClaimedBy}
			p := httputil.NewSingleHostReverseProxy(u)
			p.FlushInterval = -1
			r.Header.Set("X-Ployd-Proxied", "1")
			p.ServeHTTP(w, r)
			return
		}
		// Claimed here but not started yet (or adopted moments ago): an
		// empty log so far.
		header()
		w.WriteHeader(http.StatusOK)
		return
	case "queued", "awaiting_approval":
		header()
		w.WriteHeader(http.StatusOK)
		return
	}
	rd, err := s.ReadLog(r.Context(), id)
	if errors.Is(err, objstore.ErrNotFound) {
		header()
		w.WriteHeader(http.StatusOK) // finished without a log (e.g. cancelled while queued)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	header()
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rd)
}
