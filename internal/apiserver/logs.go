// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/runtimelogs"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

// logScope is the environment's logs, from the target the guard resolved
// (never from the request), and the oldest time the install's log
// retention (PloydConfig spec.retention.logsDays) still allows.
func (s *Server) logScope(r *http.Request) (runtimelogs.Scope, time.Time, error) {
	t := targetFrom(r)
	info, err := s.cfg.Install.Get(r.Context())
	if err != nil {
		return runtimelogs.Scope{}, time.Time{}, err
	}
	days := teamquota.EffectiveRetention(info.Retention).LogsDays
	return runtimelogs.Scope{Namespace: t.Team.Namespace, Team: t.Team.ID, Project: t.Project.ID,
		Environment: t.Env.ID}, s.now().AddDate(0, 0, -int(days)), nil
}

func lineToAPI(l runtimelogs.Line) apiv1.RuntimeLogLine {
	out := apiv1.RuntimeLogLine{At: l.At, Text: l.Text}
	if l.Pod != "" {
		out.Pod = &l.Pod
	}
	if l.Stream == "stdout" || l.Stream == "stderr" {
		out.Stream = new(apiv1.RuntimeLogLineStream(l.Stream))
	}
	return out
}

// ListEnvironmentLogs implements GET /environments/{environment}/logs. The
// cursor is the time in nanoseconds of the last line of the previous page.
func (s *Server) ListEnvironmentLogs(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId,
	params apiv1.ListEnvironmentLogsParams) {
	if s.cfg.Logs == nil {
		notImplemented(w, "runtime logs")
		return
	}
	scope, floor, err := s.logScope(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p := runtimelogs.Params{End: s.now(), Limit: 100}
	if params.End != nil {
		p.End = *params.End
	}
	p.Start = p.End.Add(-time.Hour)
	if params.Start != nil {
		p.Start = *params.Start
	}
	if params.Limit != nil {
		p.Limit = min(max(*params.Limit, 1), 1000)
	}
	p.Forward = params.Direction != nil && *params.Direction == "forward"
	if params.Q != nil {
		if len(*params.Q) > 200 {
			s.fail(w, r, errBadRequest("q is at most 200 bytes"))
			return
		}
		p.Contains = *params.Q
	}
	if params.Cursor != nil && *params.Cursor != "" {
		ns, err := strconv.ParseInt(*params.Cursor, 10, 64)
		if err != nil {
			s.fail(w, r, errBadRequest("invalid cursor"))
			return
		}
		if p.Forward {
			p.Start = time.Unix(0, ns+1)
		} else {
			p.End = time.Unix(0, ns)
		}
	}
	p.Start = laterOf(p.Start, floor)
	lines, more, err := s.cfg.Logs.Query(r.Context(), scope, p)
	if err != nil {
		s.log.Warn("runtime logs: query failed", "environment", scope.Environment, "err", err)
		writeError(w, http.StatusBadGateway, "bad_gateway", "the log store did not answer")
		return
	}
	out := apiv1.RuntimeLogList{Items: make([]apiv1.RuntimeLogLine, 0, len(lines))}
	for _, l := range lines {
		out.Items = append(out.Items, lineToAPI(l))
	}
	if more && len(lines) > 0 {
		out.NextCursor = new(strconv.FormatInt(lines[len(lines)-1].At.UnixNano(), 10))
	}
	writeJSON(w, http.StatusOK, out)
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// StreamEnvironmentLogs implements GET /environments/{environment}/logs/stream.
// If the source ends or fails the stream ends with a retry hint and the
// client resumes with Last-Event-ID.
func (s *Server) StreamEnvironmentLogs(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId,
	params apiv1.StreamEnvironmentLogsParams) {
	if s.cfg.Logs == nil {
		notImplemented(w, "runtime logs")
		return
	}
	scope, floor, err := s.logScope(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	contains := ""
	if params.Q != nil {
		if len(*params.Q) > 200 {
			s.fail(w, r, errBadRequest("q is at most 200 bytes"))
			return
		}
		contains = *params.Q
	}
	since := s.now()
	if params.Since != nil {
		since = *params.Since
	}
	if params.LastEventID != nil && *params.LastEventID != "" {
		if ns, err := strconv.ParseInt(*params.LastEventID, 10, 64); err == nil {
			since = time.Unix(0, ns+1)
		}
	}
	since = laterOf(since, floor)

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // the server's WriteTimeout must not cut a stream
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	var mu sync.Mutex
	write := func(format string, a ...any) error {
		mu.Lock()
		defer mu.Unlock()
		if _, err := fmt.Fprintf(w, format, a...); err != nil {
			return err
		}
		return rc.Flush()
	}
	_ = write(": tailing\n\n")

	ctx := r.Context()
	go func() {
		beat := time.NewTicker(15 * time.Second)
		defer beat.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-beat.C:
				if write(": ping\n\n") != nil {
					return
				}
			}
		}
	}()
	err = s.cfg.Logs.Tail(ctx, scope, since, contains, func(l runtimelogs.Line) error {
		b, err := json.Marshal(lineToAPI(l))
		if err != nil {
			return err
		}
		return write("id: %d\nevent: log\ndata: %s\n\n", l.At.UnixNano(), b)
	})
	if err != nil && ctx.Err() == nil {
		s.log.Warn("runtime logs: tail ended", "environment", scope.Environment, "err", err)
		_ = write("retry: 3000\n\n")
	}
}
