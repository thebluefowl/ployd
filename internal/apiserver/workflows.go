// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/workflows"
)

// WorkflowEngine is internal/workflows.Engine.
type WorkflowEngine interface {
	Start(ctx context.Context, wf db.Workflow, kind string, input map[string]any, dedupe string) (db.WorkflowRun, error)
	Webhook(ctx context.Context, id string, h http.Header, q url.Values, body []byte) (db.WorkflowRun, error)
	Validate(d workflows.Definition, secrets []string) error
}

// HookPath is where a workflow's webhook is also served, for
// hooks.<main domain>/w/<id>; the same handler answers
// /api/v1/hooks/<id>.
const HookPath = "/w/"

// ReceiveWorkflowHook implements POST /hooks/{workflow}.
func (s *Server) ReceiveWorkflowHook(w http.ResponseWriter, r *http.Request, id apiv1.WorkflowId) {
	if s.cfg.Workflows == nil {
		notImplemented(w, "workflows")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, workflows.MaxHookBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "the body is over 1 MiB")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", "cannot read body")
		return
	}
	run, err := s.cfg.Workflows.Webhook(r.Context(), id, r.Header, r.URL.Query(), body)
	switch {
	case errors.Is(err, workflows.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "not found")
	case errors.Is(err, workflows.ErrBadSignature):
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid webhook signature")
	case err != nil:
		s.fail(w, r, err)
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"runId": run.ID})
	}
}

// ListWorkflows implements GET /teams/{team}/workflows.
func (s *Server) ListWorkflows(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	list, err := s.store.Workflows.ListByTeam(r.Context(), targetFrom(r).Team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]apiv1.Workflow, 0, len(list))
	for _, wf := range list {
		v, err := s.workflowToAPI(r.Context(), wf)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// CreateWorkflow implements POST /teams/{team}/workflows.
func (s *Server) CreateWorkflow(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	s.saveWorkflow(w, r, db.Workflow{TeamID: targetFrom(r).Team.ID}, http.StatusCreated)
}

// UpdateWorkflow implements PUT /workflows/{workflow}.
func (s *Server) UpdateWorkflow(w http.ResponseWriter, r *http.Request, _ apiv1.WorkflowId) {
	s.saveWorkflow(w, r, *targetFrom(r).Workflow, http.StatusOK)
}

// saveWorkflow creates (wf.ID empty) or replaces a workflow from the body.
func (s *Server) saveWorkflow(w http.ResponseWriter, r *http.Request, wf db.Workflow, status int) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	if s.cfg.Workflows == nil {
		notImplemented(w, "workflows")
		return
	}
	var in apiv1.WorkflowInput
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	var def workflows.Definition
	raw, _ := json.Marshal(in)
	_ = json.Unmarshal(raw, &def)
	secrets := map[string]string{}
	if in.Secrets != nil {
		secrets = *in.Secrets
	}
	names := make([]string, 0, len(secrets))
	for n := range secrets {
		if !workflows.ValidSecretName(n) {
			s.fail(w, r, errBadRequest("secret name "+n+" must be letters, digits and underscores, not starting with a digit"))
			return
		}
		names = append(names, n)
	}
	if in.Name == "" || len(in.Name) > 100 {
		s.fail(w, r, errBadRequest("name is required (at most 100 characters)"))
		return
	}
	if err := s.cfg.Workflows.Validate(def, names); err != nil {
		s.fail(w, r, errBadRequest(err.Error()))
		return
	}
	if id := def.Trigger.ProjectID; id != "" {
		p, err := s.store.Projects.Get(ctx, id)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			s.fail(w, r, err)
			return
		}
		if err != nil || p.TeamID != wf.TeamID {
			s.fail(w, r, errBadRequest("trigger projectId is not a project of this team"))
			return
		}
	}
	wf.Name, wf.Graph, wf.Trigger = in.Name, def.Graph(), def.TriggerMap()
	wf.Enabled = in.Enabled != nil && *in.Enabled
	create := wf.ID == ""
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if create {
			wf, err = rp.Workflows.Create(ctx, wf)
		} else {
			wf, err = rp.Workflows.Update(ctx, wf)
		}
		if err != nil {
			return err
		}
		if err := rp.Workflows.SetSecrets(ctx, wf.ID, secrets); err != nil {
			return err
		}
		action := "workflow.update"
		if create {
			action = "workflow.create"
		}
		return s.auditTx(ctx, rp, c, wf.TeamID, action, "workflow", wf.ID,
			map[string]any{"name": wf.Name, "trigger": def.Trigger.Type, "enabled": wf.Enabled})
	})
	if errors.Is(err, db.ErrNoKeys) {
		err = errBadRequest("this install has no encryption key: workflow secrets cannot be stored")
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out, err := s.workflowToAPI(ctx, wf)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, status, out)
}

// GetWorkflow implements GET /workflows/{workflow}.
func (s *Server) GetWorkflow(w http.ResponseWriter, r *http.Request, _ apiv1.WorkflowId) {
	out, err := s.workflowToAPI(r.Context(), *targetFrom(r).Workflow)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteWorkflow implements DELETE /workflows/{workflow}.
func (s *Server) DeleteWorkflow(w http.ResponseWriter, r *http.Request, _ apiv1.WorkflowId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	wf := targetFrom(r).Workflow
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Workflows.Delete(ctx, wf.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, wf.TeamID, "workflow.delete", "workflow", wf.ID, map[string]any{"name": wf.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListWorkflowRuns implements GET /workflows/{workflow}/runs.
func (s *Server) ListWorkflowRuns(w http.ResponseWriter, r *http.Request, _ apiv1.WorkflowId, params apiv1.ListWorkflowRunsParams) {
	runs, next, err := s.store.Workflows.ListRuns(r.Context(), targetFrom(r).Workflow.ID, page(params.Cursor, params.Limit))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := apiv1.WorkflowRunList{Items: make([]apiv1.WorkflowRun, 0, len(runs))}
	for _, run := range runs {
		out.Items = append(out.Items, workflowRunToAPI(run))
	}
	if next != "" {
		out.NextCursor = &next
	}
	writeJSON(w, http.StatusOK, out)
}

// RunWorkflow implements POST /workflows/{workflow}/runs (the manual
// trigger); the request body, if any, is {{trigger.body}}.
func (s *Server) RunWorkflow(w http.ResponseWriter, r *http.Request, _ apiv1.WorkflowId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	if s.cfg.Workflows == nil {
		notImplemented(w, "workflows")
		return
	}
	wf := *targetFrom(r).Workflow
	var body map[string]any
	if r.ContentLength != 0 {
		if err := decode(r, &body); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	run, err := s.cfg.Workflows.Start(ctx, wf, workflows.TriggerManual, map[string]any{"body": body}, "")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.auditTx(ctx, s.store.Repos, c, wf.TeamID, "workflow.run", "workflow", wf.ID, map[string]any{"runId": run.ID}); err != nil {
		s.log.Warn("audit workflow run", "workflow", wf.ID, "err", err)
	}
	writeJSON(w, http.StatusAccepted, workflowRunToAPI(run))
}

// GetWorkflowRun implements GET /workflow-runs/{workflowRun}.
func (s *Server) GetWorkflowRun(w http.ResponseWriter, r *http.Request, _ string) {
	run := *targetFrom(r).WorkflowRun
	steps, err := s.store.Workflows.ListStepRuns(r.Context(), run.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := workflowRunToAPI(run)
	attempts := make([]apiv1.WorkflowStepAttempt, 0, len(steps))
	for _, st := range steps {
		attempts = append(attempts, apiv1.WorkflowStepAttempt{Step: st.Step, Attempt: st.Attempt,
			Status: apiv1.WorkflowStepAttemptStatus(st.Status), Input: nilIfEmpty(st.Input), Output: nilIfEmpty(st.Output),
			Error: st.Error, StartedAt: st.StartedAt, FinishedAt: st.FinishedAt})
	}
	out.Attempts = &attempts
	writeJSON(w, http.StatusOK, out)
}

func nilIfEmpty(m map[string]any) *map[string]any {
	if m == nil {
		return nil
	}
	return &m
}

func workflowRunToAPI(r db.WorkflowRun) apiv1.WorkflowRun {
	return apiv1.WorkflowRun{Id: r.ID, WorkflowId: r.WorkflowID, Version: r.Version,
		Status: apiv1.WorkflowRunStatus(r.Status), TriggerKind: apiv1.WorkflowRunTriggerKind(r.TriggerKind),
		Input: nilIfEmpty(r.Input), Output: nilIfEmpty(r.Output), Error: r.Error, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt}
}

func (s *Server) workflowToAPI(ctx context.Context, wf db.Workflow) (apiv1.Workflow, error) {
	def, err := workflows.FromColumns(wf.Graph, wf.Trigger)
	if err != nil {
		return apiv1.Workflow{}, err
	}
	names, err := s.store.Workflows.SecretNames(ctx, wf.ID)
	if err != nil {
		return apiv1.Workflow{}, err
	}
	out := apiv1.Workflow{Id: wf.ID, TeamId: wf.TeamID, Name: wf.Name, Enabled: wf.Enabled, Version: wf.Version,
		SecretNames: names, CreatedAt: wf.CreatedAt, UpdatedAt: wf.UpdatedAt}
	raw, _ := json.Marshal(def)
	if err := json.Unmarshal(raw, &out); err != nil { // fills trigger and steps
		return apiv1.Workflow{}, err
	}
	if out.Steps == nil {
		out.Steps = []apiv1.WorkflowStep{} // the contract's steps is a list, never null
	}
	return out, nil
}
