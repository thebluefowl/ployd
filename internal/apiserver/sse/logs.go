// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package sse

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
)

// maxLine bounds one log line read from the builder.
const maxLine = 1 << 20

func terminal(status string) bool {
	switch status {
	case "succeeded", "failed", "cancelled", "skipped":
		return true
	}
	return false
}

// logLine is the LogLine schema.
type logLine struct {
	Seq    int64     `json:"seq"`
	At     time.Time `json:"at"`
	Stream string    `json:"stream"`
	Step   string    `json:"step,omitempty"`
	Text   string    `json:"text"`
}

// parseLine turns one builder line into a LogLine. The builder may send
// plain text or a JSON LogLine per line; plain lines are numbered by their
// position (1-based), so the same line gets the same seq on every replay,
// which is what Last-Event-ID resumes on.
func parseLine(raw string, n int64) logLine {
	if strings.HasPrefix(raw, "{") {
		var l struct {
			Seq    *int64     `json:"seq"`
			At     *time.Time `json:"at"`
			Stream string     `json:"stream"`
			Step   string     `json:"step"`
			Text   *string    `json:"text"`
		}
		if json.Unmarshal([]byte(raw), &l) == nil && l.Text != nil {
			out := logLine{Seq: n, At: time.Now().UTC(), Stream: "stdout", Step: l.Step, Text: *l.Text}
			if l.Seq != nil {
				out.Seq = *l.Seq
			}
			if l.At != nil {
				out.At = l.At.UTC()
			}
			switch l.Stream {
			case "stdout", "stderr", "system":
				out.Stream = l.Stream
			}
			return out
		}
	}
	return logLine{Seq: n, At: time.Now().UTC(), Stream: "stdout", Text: raw}
}

// StreamBuildLogs serves GET /builds/{build}/logs by proxying ployd-build's
// GET /builds/{id}/logs?follow=1. Each line is a `log` event whose id is
// the line's seq; lines up to Last-Event-ID are skipped. When the build has
// ended and the log is complete, an `end` event carries its status. If the
// builder's stream ends while the build still runs, the response ends with
// a retry hint and the client resumes with Last-Event-ID. A build the
// caller cannot view is 404.
func (h *Handler) StreamBuildLogs(w http.ResponseWriter, r *http.Request, build apiv1.BuildId,
	params apiv1.StreamBuildLogsParams) {
	grants, err := h.cfg.Caller(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in first")
		return
	}
	ctx := r.Context()
	b, err := h.cfg.Store.Builds.Get(ctx, build)
	if err == nil {
		var p db.Project
		if p, err = h.cfg.Store.Projects.Get(ctx, b.ProjectID); err == nil && !canView(grants, p.TeamID, p.ID) {
			err = db.ErrNotFound
		}
	}
	if errors.Is(err, db.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such build")
		return
	}
	if err != nil {
		h.log.Error("build logs: read build", "build", build, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read the build")
		return
	}
	var after int64
	if v := deref(params.LastEventID); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}

	st := startStream(w)
	// A build that has not started has no log yet: wait for it.
	status := b.Status
	for status == "queued" || status == "awaiting_approval" {
		if err := st.comment("waiting for the build to start"); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(h.cfg.Poll, time.Second)):
		}
		if status, err = h.status(ctx, build); err != nil {
			_ = st.retry(2 * time.Second)
			return
		}
	}

	ok := h.proxyLog(ctx, st, build, after)
	if ctx.Err() != nil {
		return
	}
	if status, err = h.status(ctx, build); err != nil {
		_ = st.retry(2 * time.Second)
		return
	}
	if terminal(status) {
		if !ok {
			// Cancelled or skipped before it ran, or the builder no longer
			// has the log: nothing more will come.
			h.log.Info("build logs: ended without a full log from the builder", "build", build, "status", status)
		}
		_ = st.event("", "end", map[string]string{"status": status})
		return
	}
	_ = st.retry(time.Second)
}

func (h *Handler) status(ctx context.Context, id string) (string, error) {
	b, err := h.cfg.Store.Builds.Get(ctx, id)
	return b.Status, err
}

// proxyLog copies the builder's log to st, skipping seq <= after. It
// reports whether the builder sent the whole log (a 200 that ended
// cleanly).
func (h *Handler) proxyLog(ctx context.Context, st *stream, build string, after int64) bool {
	u := h.cfg.BuilderURL + "/builds/" + url.PathEscape(build) + "/logs?follow=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	resp, err := h.cfg.Client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			h.log.Warn("build logs: builder unreachable", "build", build, "err", err)
		}
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		h.log.Warn("build logs: builder answered", "build", build, "status", resp.Status)
		return false
	}

	type item struct {
		line string
		err  error
	}
	lines := make(chan item)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64<<10), maxLine)
		for sc.Scan() {
			select {
			case lines <- item{line: sc.Text()}:
			case <-ctx.Done():
				return
			}
		}
		if err := sc.Err(); err != nil {
			select {
			case lines <- item{err: err}:
			case <-ctx.Done():
			}
		}
	}()

	beat := time.NewTicker(h.cfg.Heartbeat)
	defer beat.Stop()
	var n int64
	for {
		select {
		case <-ctx.Done():
			return false
		case <-beat.C:
			if err := st.comment("ping"); err != nil {
				return false
			}
		case it, open := <-lines:
			if !open {
				return true
			}
			if it.err != nil {
				return false
			}
			n++
			l := parseLine(strings.TrimRight(it.line, "\r"), n)
			if l.Seq <= after {
				continue
			}
			if err := st.event(strconv.FormatInt(l.Seq, 10), "log", l); err != nil {
				return false
			}
		}
	}
}
