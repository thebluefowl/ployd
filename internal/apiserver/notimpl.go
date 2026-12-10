// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"net/http"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
)

// Every served operation is implemented since wave 7; the guard's notYet
// (guard.go) is where a later phase's operations wait, answering 501.

// StreamBuildLogs implements GET /builds/{build}/logs through Config.Streams.
func (s *Server) StreamBuildLogs(w http.ResponseWriter, r *http.Request, build apiv1.BuildId, params apiv1.StreamBuildLogsParams) {
	if s.cfg.Streams == nil {
		notImplemented(w, "build log streaming")
		return
	}
	s.cfg.Streams.StreamBuildLogs(w, r, build, params)
}

// StreamEvents implements GET /events/stream through Config.Streams.
func (s *Server) StreamEvents(w http.ResponseWriter, r *http.Request, params apiv1.StreamEventsParams) {
	if s.cfg.Streams == nil {
		notImplemented(w, "event streaming")
		return
	}
	s.cfg.Streams.StreamEvents(w, r, params)
}
