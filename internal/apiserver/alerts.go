// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/thebluefowl/ployd/internal/alerting"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/extdb"
	"github.com/thebluefowl/ployd/internal/metricsq"
)

// Metrics and alerts (WP-20 b). Metric queries are named series scoped by
// the environment the guard resolved (internal/metricsq). Alert rules are
// rows in Postgres; each change enqueues the outbox kind alerting.OutboxKind,
// which ployd-operator renders into the Prometheus rule file. Prometheus
// posts firing and resolved alerts back to alerting.Receiver, which writes
// alert.fired / alert.resolved and notifies the rule's channels.

const maxMetricRange = 31 * 24 * time.Hour

// GetEnvironmentMetrics implements GET /environments/{environment}/metrics.
func (s *Server) GetEnvironmentMetrics(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId,
	params apiv1.GetEnvironmentMetricsParams) {
	if s.cfg.Metrics == nil {
		notImplemented(w, "metrics")
		return
	}
	series := metricsq.Series(params.Series)
	if !series.Valid() {
		s.fail(w, r, errBadRequest("unknown series"))
		return
	}
	end := s.now()
	if params.End != nil {
		end = *params.End
	}
	start := end.Add(-time.Hour)
	if params.Start != nil {
		start = *params.Start
	}
	if !start.Before(end) || end.Sub(start) > maxMetricRange {
		s.fail(w, r, errBadRequest("start must be before end, at most 31 days apart"))
		return
	}
	step := max(end.Sub(start)/60, 15*time.Second).Truncate(time.Second)
	if params.Step != nil {
		step = time.Duration(*params.Step) * time.Second
	}
	if step < 15*time.Second || end.Sub(start)/step > 1000 {
		s.fail(w, r, errBadRequest("step: at least 15 seconds and at most 1000 points"))
		return
	}
	t := targetFrom(r)
	res, err := s.cfg.Metrics.Query(r.Context(), metricsq.Scope{Namespace: t.Team.Namespace, Environment: t.Env.ID},
		series, start, end, step)
	switch {
	case errors.Is(err, metricsq.ErrUnsupported):
		notImplemented(w, string(series)+" needs Prometheus (observability lite, full or external)")
		return
	case err != nil:
		s.log.Warn("metrics: query failed", "environment", t.Env.ID, "series", series, "err", err)
		writeError(w, http.StatusBadGateway, "bad_gateway", "the metrics store did not answer")
		return
	}
	out := apiv1.EnvironmentMetrics{Series: params.Series, Unit: series.Unit(), Current: res.Current,
		Source: apiv1.EnvironmentMetricsSource("prometheus"), Points: []struct {
			At    time.Time `json:"at"`
			Value float64   `json:"value"`
		}{}}
	if res.Current {
		out.Source = apiv1.EnvironmentMetricsSource("metrics-server")
	}
	for _, p := range res.Points {
		out.Points = append(out.Points, struct {
			At    time.Time `json:"at"`
			Value float64   `json:"value"`
		}{p.At, p.Value})
	}
	writeJSON(w, http.StatusOK, out)
}

func alertRuleToAPI(a db.AlertRule) apiv1.AlertRule {
	out := apiv1.AlertRule{Id: a.ID, Name: a.Name, Series: apiv1.MetricSeries(a.Expression), Op: apiv1.AlertRuleOp(a.Op),
		Threshold: derefF(a.Threshold), ForSeconds: a.ForSeconds, Severity: apiv1.AlertRuleSeverity(a.Severity),
		ChannelIds: a.ChannelIDs, Enabled: a.Enabled, State: apiv1.AlertRuleState("ok"), FiringSince: a.FiringSince,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt}
	if a.EnvironmentID != nil {
		out.EnvironmentId = *a.EnvironmentID
	}
	if a.FiringSince != nil {
		out.State = apiv1.AlertRuleState("firing")
	}
	return out
}

// checkRule validates a rule that is about to be saved and that its
// channels belong to the team.
func (s *Server) checkRule(r *http.Request, a db.AlertRule) error {
	if n := len(strings.TrimSpace(a.Name)); n < 1 || len(a.Name) > 100 {
		return errBadRequest("name: 1 to 100 characters")
	}
	if !metricsq.Series(a.Expression).Valid() {
		return errBadRequest("series: unknown series")
	}
	if a.Op != "gt" && a.Op != "lt" {
		return errBadRequest("op: gt or lt")
	}
	if a.ForSeconds < 0 || a.ForSeconds > 86400 {
		return errBadRequest("forSeconds: 0 to 86400")
	}
	if !slices.Contains([]string{"info", "warning", "critical"}, a.Severity) {
		return errBadRequest("severity: info, warning or critical")
	}
	if len(a.ChannelIDs) > 20 {
		return errBadRequest("channelIds: at most 20")
	}
	if len(a.ChannelIDs) > 0 {
		ids := slices.Clone(a.ChannelIDs)
		slices.Sort(ids)
		ids = slices.Compact(ids)
		chans, err := s.store.Alerts.ChannelsByIDs(r.Context(), a.TeamID, ids)
		if err != nil {
			return err
		}
		if len(chans) != len(ids) {
			return errBadRequest("channelIds: a channel is not in this team")
		}
	}
	return nil
}

// ListAlertRules implements GET /environments/{environment}/alert-rules.
func (s *Server) ListAlertRules(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	rules, err := s.store.Alerts.ListRulesByEnvironment(r.Context(), targetFrom(r).Env.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.AlertRule{}
	for _, a := range rules {
		out = append(out, alertRuleToAPI(a))
	}
	writeJSON(w, http.StatusOK, struct {
		Items []apiv1.AlertRule `json:"items"`
	}{out})
}

// CreateAlertRule implements POST /environments/{environment}/alert-rules.
func (s *Server) CreateAlertRule(w http.ResponseWriter, r *http.Request, _ apiv1.EnvironmentId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var present struct {
		Threshold *float64 `json:"threshold"`
	}
	if err := peekBody(r, &present); err != nil {
		s.fail(w, r, err)
		return
	}
	if present.Threshold == nil {
		s.fail(w, r, errBadRequest("threshold is required"))
		return
	}
	var in apiv1.CreateAlertRuleJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	a := db.AlertRule{TeamID: t.Team.ID, ProjectID: &t.Project.ID, EnvironmentID: &t.Env.ID, Name: strings.TrimSpace(in.Name),
		Expression: string(in.Series), Threshold: &in.Threshold, Op: "gt", ForSeconds: 60, Severity: "warning", Enabled: true}
	if in.Op != nil {
		a.Op = string(*in.Op)
	}
	if in.ForSeconds != nil {
		a.ForSeconds = *in.ForSeconds
	}
	if in.Severity != nil {
		a.Severity = string(*in.Severity)
	}
	if in.ChannelIds != nil {
		a.ChannelIDs = *in.ChannelIds
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	if err := s.checkRule(r, a); err != nil {
		s.fail(w, r, err)
		return
	}
	var saved db.AlertRule
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if saved, err = rp.Alerts.CreateRule(ctx, a); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, alerting.OutboxKind, alerting.OutboxObject); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Team.ID, "alert_rule.create", "alert_rule", saved.ID,
			map[string]any{"name": saved.Name, "series": saved.Expression, "environmentId": t.Env.ID})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, alertRuleToAPI(saved))
}

// GetAlertRule implements GET /alert-rules/{alertRule}.
func (s *Server) GetAlertRule(w http.ResponseWriter, r *http.Request, _ apiv1.AlertRuleId) {
	writeJSON(w, http.StatusOK, alertRuleToAPI(*targetFrom(r).AlertRule))
}

// UpdateAlertRule implements PATCH /alert-rules/{alertRule}.
func (s *Server) UpdateAlertRule(w http.ResponseWriter, r *http.Request, _ apiv1.AlertRuleId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	var in apiv1.UpdateAlertRuleJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	a := *t.AlertRule
	if in.Name != nil {
		a.Name = strings.TrimSpace(*in.Name)
	}
	if in.Series != nil {
		a.Expression = string(*in.Series)
	}
	if in.Op != nil {
		a.Op = string(*in.Op)
	}
	if in.Threshold != nil {
		a.Threshold = in.Threshold
	}
	if in.ForSeconds != nil {
		a.ForSeconds = *in.ForSeconds
	}
	if in.Severity != nil {
		a.Severity = string(*in.Severity)
	}
	if in.ChannelIds != nil {
		a.ChannelIDs = *in.ChannelIds
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	if err := s.checkRule(r, a); err != nil {
		s.fail(w, r, err)
		return
	}
	var saved db.AlertRule
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		if saved, err = rp.Alerts.UpdateRule(ctx, a); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, alerting.OutboxKind, alerting.OutboxObject); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Team.ID, "alert_rule.update", "alert_rule", saved.ID, map[string]any{"name": saved.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, alertRuleToAPI(saved))
}

// DeleteAlertRule implements DELETE /alert-rules/{alertRule}.
func (s *Server) DeleteAlertRule(w http.ResponseWriter, r *http.Request, _ apiv1.AlertRuleId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Alerts.DeleteRule(ctx, t.AlertRule.ID); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, alerting.OutboxKind, alerting.OutboxObject); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Team.ID, "alert_rule.delete", "alert_rule", t.AlertRule.ID,
			map[string]any{"name": t.AlertRule.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func channelToAPI(c db.NotificationChannel) apiv1.NotificationChannel {
	return apiv1.NotificationChannel{Id: c.ID, TeamId: c.TeamID, Name: c.Name, Kind: apiv1.NotificationChannelKind(c.Kind),
		Target: alerting.Describe(c.Kind, c.Target), CreatedAt: c.CreatedAt}
}

// ListNotificationChannels implements GET /teams/{team}/notification-channels.
func (s *Server) ListNotificationChannels(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	cs, err := s.store.Alerts.ListChannels(r.Context(), targetFrom(r).Team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []apiv1.NotificationChannel{}
	for _, c := range cs {
		out = append(out, channelToAPI(c))
	}
	writeJSON(w, http.StatusOK, struct {
		Items []apiv1.NotificationChannel `json:"items"`
	}{out})
}

// CreateNotificationChannel implements POST /teams/{team}/notification-channels.
func (s *Server) CreateNotificationChannel(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	team := targetFrom(r).Team
	var in apiv1.CreateNotificationChannelJSONRequestBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if !extdb.ValidName(in.Name) {
		s.fail(w, r, errBadRequest("name: lowercase letters, digits and -, at most 52 characters"))
		return
	}
	if err := alerting.ValidateTarget(string(in.Kind), in.Target, s.cfg.EmailChannels); err != nil {
		s.fail(w, r, errBadRequest(err.Error()))
		return
	}
	var saved db.NotificationChannel
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		var err error
		saved, err = rp.Alerts.CreateChannel(ctx, db.NotificationChannel{TeamID: team.ID, Name: in.Name,
			Kind: string(in.Kind), Target: in.Target, CreatedBy: optString(c.ActorID())})
		if errors.Is(err, db.ErrConflict) {
			return errConflict("conflict", "the team already has a channel named "+in.Name)
		}
		if err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, team.ID, "notification_channel.create", "notification_channel", saved.ID,
			map[string]any{"name": saved.Name, "kind": saved.Kind, "target": alerting.Describe(saved.Kind, saved.Target)})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, channelToAPI(saved))
}

// DeleteNotificationChannel implements DELETE /notification-channels/{channel}.
func (s *Server) DeleteNotificationChannel(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	t := targetFrom(r)
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		if err := rp.Alerts.DeleteChannel(ctx, t.Channel.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.Team.ID, "notification_channel.delete", "notification_channel", t.Channel.ID,
			map[string]any{"name": t.Channel.Name})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func derefF(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}
