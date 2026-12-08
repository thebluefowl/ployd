// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"net/http"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
)

// The guard answers 501 for these before they are called: Phase 2+
// operations, and the Phase 1 job operations WP-19 implements. They exist
// to satisfy apiv1.ServerInterface.

func (s *Server) later(w http.ResponseWriter) { notImplemented(w, "this operation") }

func (s *Server) CreateTeam(w http.ResponseWriter, _ *http.Request)                 { s.later(w) }
func (s *Server) UpdateTeam(w http.ResponseWriter, _ *http.Request, _ apiv1.TeamId) { s.later(w) }
func (s *Server) DeleteTeam(w http.ResponseWriter, _ *http.Request, _ apiv1.TeamId) { s.later(w) }
func (s *Server) SetMember(w http.ResponseWriter, _ *http.Request, _ apiv1.TeamId, _ string) {
	s.later(w)
}
func (s *Server) RemoveMember(w http.ResponseWriter, _ *http.Request, _ apiv1.TeamId, _ string) {
	s.later(w)
}
func (s *Server) CreateRole(w http.ResponseWriter, _ *http.Request, _ apiv1.TeamId) { s.later(w) }
func (s *Server) UpdateRole(w http.ResponseWriter, _ *http.Request, _ apiv1.TeamId, _ apiv1.RoleId) {
	s.later(w)
}
func (s *Server) DeleteRole(w http.ResponseWriter, _ *http.Request, _ apiv1.TeamId, _ apiv1.RoleId) {
	s.later(w)
}
func (s *Server) RevealEnvVar(w http.ResponseWriter, _ *http.Request, _ string)        { s.later(w) }
func (s *Server) ApproveBuild(w http.ResponseWriter, _ *http.Request, _ apiv1.BuildId) { s.later(w) }
func (s *Server) DeleteEnvironment(w http.ResponseWriter, _ *http.Request, _ apiv1.EnvironmentId) {
	s.later(w)
}
func (s *Server) WakeEnvironment(w http.ResponseWriter, _ *http.Request, _ apiv1.EnvironmentId) {
	s.later(w)
}
func (s *Server) CreateShareLink(w http.ResponseWriter, _ *http.Request, _ apiv1.EnvironmentId) {
	s.later(w)
}
func (s *Server) PromoteRelease(w http.ResponseWriter, _ *http.Request, _ apiv1.ReleaseId) {
	s.later(w)
}
func (s *Server) ListDomains(w http.ResponseWriter, _ *http.Request, _ apiv1.ProjectId)  { s.later(w) }
func (s *Server) CreateDomain(w http.ResponseWriter, _ *http.Request, _ apiv1.ProjectId) { s.later(w) }
func (s *Server) GetDomain(w http.ResponseWriter, _ *http.Request, _ string)             { s.later(w) }
func (s *Server) DeleteDomain(w http.ResponseWriter, _ *http.Request, _ string)          { s.later(w) }
func (s *Server) VerifyDomain(w http.ResponseWriter, _ *http.Request, _ string)          { s.later(w) }
func (s *Server) ListTokens(w http.ResponseWriter, _ *http.Request)                      { s.later(w) }
func (s *Server) CreateToken(w http.ResponseWriter, _ *http.Request)                     { s.later(w) }
func (s *Server) DeleteToken(w http.ResponseWriter, _ *http.Request, _ string)           { s.later(w) }
func (s *Server) ListJobs(w http.ResponseWriter, _ *http.Request, _ apiv1.ProjectId)     { s.later(w) }
func (s *Server) CreateJob(w http.ResponseWriter, _ *http.Request, _ apiv1.ProjectId)    { s.later(w) }
func (s *Server) GetJob(w http.ResponseWriter, _ *http.Request, _ apiv1.JobId)           { s.later(w) }
func (s *Server) UpdateJob(w http.ResponseWriter, _ *http.Request, _ apiv1.JobId)        { s.later(w) }
func (s *Server) DeleteJob(w http.ResponseWriter, _ *http.Request, _ apiv1.JobId)        { s.later(w) }
func (s *Server) ListJobRuns(w http.ResponseWriter, _ *http.Request, _ apiv1.JobId, _ apiv1.ListJobRunsParams) {
	s.later(w)
}
func (s *Server) RunJob(w http.ResponseWriter, _ *http.Request, _ apiv1.JobId) { s.later(w) }
func (s *Server) GetJobRun(w http.ResponseWriter, _ *http.Request, _ string)   { s.later(w) }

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
