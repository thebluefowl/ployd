// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/metricsq"
	"github.com/thebluefowl/ployd/internal/teamquota"
	"github.com/thebluefowl/ployd/internal/usage"
)

// Usage and the audit log viewer (WP-22). Build minutes and concurrent
// builds come from the builds table; CPU/memory hours and requests from
// Prometheus (metricsq.Totaler) and are listed with a reason when there is
// none; storage and pods are what the team namespace's ResourceQuota
// reports in use (Config.QuotaUsed), which the operator already enforces.

// GetTeamUsage implements GET /teams/{team}/usage.
func (s *Server) GetTeamUsage(w http.ResponseWriter, r *http.Request, _ apiv1.TeamId) {
	ctx := r.Context()
	team := *targetFrom(r).Team
	start, end, _ := usage.Period(s.now())
	us, err := s.store.Builds.BuildUsage(ctx, start, team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var bu db.TeamBuildUsage
	if len(us) > 0 {
		bu = us[0]
	}
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	own := teamquota.FromMap(team.Quota)
	eff := teamquota.Effective(info.TeamQuota, own)

	var items []apiv1.UsageItem
	add := func(key, label, unit string, used *float64, limit float64, reason string) {
		it := apiv1.UsageItem{Key: apiv1.UsageItemKey(key), Label: label, Unit: unit}
		if reason != "" {
			it.UnavailableReason = &reason
		} else if used != nil {
			it.Used = new(float32(*used))
		}
		if limit > 0 {
			it.Limit = new(float32(limit))
			if used != nil && reason == "" {
				pct := usage.Percent(*used, limit)
				it.Percent, it.Warning = &pct, pct >= usage.WarnPercent
			}
		}
		items = append(items, it)
	}
	mins := bu.Seconds / 60
	running := float64(bu.Running)
	add("build_minutes", "Build minutes", "minutes", &mins, float64(own.BuildMinutes), "")
	add("concurrent_builds", "Concurrent builds", "builds", &running, float64(own.ConcurrentBuilds), "")

	t, why := s.metricTotals(ctx, team, start)
	for _, m := range []struct {
		key, label, unit string
		v                float64
	}{{"cpu_hours", "CPU hours", "hours", t.CPUHours}, {"memory_hours", "Memory hours", "GiB-hours", t.MemoryGiBHours},
		{"requests", "Requests", "requests", t.Requests}} {
		v := m.v
		add(m.key, m.label, m.unit, &v, 0, why)
	}

	used, why := map[string]string(nil), "needs the Kubernetes API"
	if s.cfg.QuotaUsed != nil {
		var err error
		if used, err = s.cfg.QuotaUsed(ctx, team.Namespace); err != nil {
			s.log.Warn("usage: reading the namespace quota failed", "team", team.ID, "err", err)
			why = "the namespace quota could not be read"
		} else {
			why = ""
		}
	}
	storage, limit := quantity(used["requests.storage"])/(1<<30), quantity(eff.Storage)/(1<<30)
	add("storage", "Storage", "GiB", &storage, limit, why)
	pods := quantity(used["pods"])
	add("pods", "Pods", "pods", &pods, float64(eff.Pods), why)

	queued, err := s.store.Builds.ListByTeamQueued(ctx, team.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := apiv1.TeamUsage{PeriodStart: start, PeriodEnd: end, Items: items, QueuedBuilds: make([]apiv1.Build, len(queued))}
	for i, b := range queued {
		out.QueuedBuilds[i] = buildToAPI(b)
	}
	writeJSON(w, http.StatusOK, out)
}

// metricTotals reads the team's totals since start; the string is why they
// are unavailable.
func (s *Server) metricTotals(ctx context.Context, team db.Team, since time.Time) (metricsq.Totals, string) {
	tot, ok := s.cfg.Metrics.(metricsq.Totaler)
	if !ok {
		return metricsq.Totals{}, "needs Prometheus (observability lite, full or external)"
	}
	envs, err := s.store.Environments.IDsByTeam(ctx, team.ID)
	if err == nil {
		var t metricsq.Totals
		if t, err = tot.Totals(ctx, team.Namespace, envs, s.now().Sub(since)); err == nil {
			return t, ""
		}
	}
	s.log.Warn("usage: metric totals failed", "team", team.ID, "err", err)
	return metricsq.Totals{}, "the metrics store did not answer"
}

func quantity(s string) float64 {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0
	}
	return q.AsApproximateFloat64()
}

// ListAuditLog implements GET /admin/audit (platform admins; the guard has
// checked).
func (s *Server) ListAuditLog(w http.ResponseWriter, r *http.Request, params apiv1.ListAuditLogParams) {
	f := db.AuditFilter{Team: deref(params.Team), Actor: deref(params.Actor), Action: deref(params.Action)}
	if params.From != nil {
		f.From = *params.From
	}
	if params.To != nil {
		f.To = *params.To
	}
	var before int64
	if params.Cursor != nil {
		var err error
		if before, err = strconv.ParseInt(*params.Cursor, 10, 64); err != nil || before < 0 {
			s.fail(w, r, errBadRequest("invalid cursor"))
			return
		}
	}
	limit := 50
	if params.Limit != nil {
		limit = *params.Limit
	}
	rows, err := s.store.Audit.List(r.Context(), f, before, limit+1)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var next *string
	if len(rows) > limit {
		rows = rows[:limit]
		next = new(strconv.FormatInt(rows[limit-1].ID, 10))
	}
	out := apiv1.AuditLog{Items: make([]apiv1.AuditEntry, len(rows)), NextCursor: next}
	for i, a := range rows {
		out.Items[i] = apiv1.AuditEntry{Id: a.ID, At: a.At.UTC(), ActorType: apiv1.AuditEntryActorType(a.ActorType),
			ActorId: a.ActorID, TeamId: a.TeamID, Action: a.Action, TargetType: a.TargetType, TargetId: a.TargetID,
			Details: nonNilMap(a.Details)}
	}
	writeJSON(w, http.StatusOK, out)
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
