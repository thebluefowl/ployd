// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver

import (
	"context"
	"net/http"

	"github.com/thebluefowl/ployd/api/v1alpha1"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

// The platform admin area (WP-18 c, main.md "Platform admin"): every
// user with their teams, and each team's quota. Install settings are in
// install.go. The guard lets only platform admins in (x-ployd-permission
// platform-admin); the platform admin list itself is never written here.

// ListUsers implements GET /users.
func (s *Server) ListUsers(w http.ResponseWriter, r *http.Request, params apiv1.ListUsersParams) {
	ctx := r.Context()
	users, next, err := s.store.Users.List(ctx, page(params.Cursor, params.Limit))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	info, err := s.cfg.Install.Get(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ids := make([]string, len(users))
	for i, u := range users {
		ids[i] = u.ID
	}
	teams, err := s.store.Memberships.ListTeamsOfUsers(ctx, ids)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	byUser := map[string][]db.UserTeam{}
	for _, t := range teams {
		byUser[t.UserID] = append(byUser[t.UserID], t)
	}
	out := make([]apiv1.AdminUser, len(users))
	for i, u := range users {
		au := apiv1.AdminUser{User: userToAPI(u), CreatedAt: new(u.CreatedAt.UTC()),
			// Only the PloydConfig list makes a platform admin visible here
			// (the dev bootstrap admin's is_install_admin is not shown).
			PlatformAdmin: new(info.IsPlatformAdmin(deref(u.Email), deref(u.GithubLogin)))}
		au.Teams = make([]struct {
			ProjectIds []string   `json:"projectIds"`
			RoleId     string     `json:"roleId"`
			RoleName   string     `json:"roleName"`
			Team       apiv1.Team `json:"team"`
		}, len(byUser[u.ID]))
		for j, t := range byUser[u.ID] {
			au.Teams[j].Team, au.Teams[j].RoleId, au.Teams[j].RoleName = teamToAPI(t.Team), t.RoleID, t.RoleName
			au.Teams[j].ProjectIds = nonNil(t.ProjectIDs)
		}
		out[i] = au
	}
	writeJSON(w, http.StatusOK, apiv1.AdminUserList{Items: out, NextCursor: optString(next)})
}

// SetTeamQuota implements PUT /teams/{team}/quota: it replaces the team's
// overrides and queues the team for the operator, which applies them to
// the namespace's ResourceQuota and LimitRange.
func (s *Server) SetTeamQuota(w http.ResponseWriter, r *http.Request, team apiv1.TeamId) {
	var in apiv1.TeamQuota
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	q := quotaFromAPI(in)
	if err := teamquota.Validate(q); err != nil {
		s.fail(w, r, errBadRequest(err.Error()))
		return
	}
	ctx := r.Context()
	c, _ := CallerFrom(ctx)
	var out db.Team
	err := s.store.WithTx(ctx, func(rp *db.Repos) error {
		t, err := rp.Teams.Get(ctx, team)
		if err != nil {
			return notFound(err)
		}
		t.Quota = teamquota.ToMap(q)
		if out, err = rp.Teams.Update(ctx, t); err != nil {
			return err
		}
		if _, err := rp.Outbox.Enqueue(ctx, "team", t.ID); err != nil {
			return err
		}
		return s.auditTx(ctx, rp, c, t.ID, "team.quota.update", "team", t.ID, map[string]any{"quota": t.Quota})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, teamToAPI(out))
}

func quotaFromAPI(q apiv1.TeamQuota) v1alpha1.TeamQuotaSpec {
	n := func(p *int) int32 {
		if p == nil || *p < 0 {
			return 0
		}
		return int32(min(*p, 1<<30)) //nolint:gosec // bounded above
	}
	return v1alpha1.TeamQuotaSpec{
		CPU: deref(q.Cpu), Memory: deref(q.Memory), Storage: deref(q.Storage), Pods: n(q.Pods), MaxReplicas: n(q.MaxReplicas),
		BuildMinutes: n(q.BuildMinutes), ConcurrentBuilds: n(q.ConcurrentBuilds),
		DefaultCPURequest: deref(q.DefaultCpuRequest), DefaultMemoryRequest: deref(q.DefaultMemoryRequest),
		DefaultMemoryLimit: deref(q.DefaultMemoryLimit),
	}
}

func quotaToAPI(q v1alpha1.TeamQuotaSpec) apiv1.TeamQuota {
	n := func(v int32) *int {
		if v <= 0 {
			return nil
		}
		return new(int(v))
	}
	return apiv1.TeamQuota{
		Cpu: optString(q.CPU), Memory: optString(q.Memory), Storage: optString(q.Storage), Pods: n(q.Pods),
		MaxReplicas: n(q.MaxReplicas), BuildMinutes: n(q.BuildMinutes), ConcurrentBuilds: n(q.ConcurrentBuilds),
		DefaultCpuRequest:    optString(q.DefaultCPURequest),
		DefaultMemoryRequest: optString(q.DefaultMemoryRequest), DefaultMemoryLimit: optString(q.DefaultMemoryLimit),
	}
}

func retentionFromAPI(r apiv1.Retention) v1alpha1.RetentionSpec {
	n := func(p *int) int32 {
		if p == nil {
			return 0
		}
		if *p < 0 || *p > 1<<30 {
			return -1 // refused by ValidateRetention
		}
		return int32(*p) //nolint:gosec // bounded above
	}
	return v1alpha1.RetentionSpec{LogsDays: n(r.LogsDays), MetricsDays: n(r.MetricsDays),
		BuildHistoryDays: n(r.BuildHistoryDays), JobRunsDays: n(r.JobRunsDays)}
}

func retentionToAPI(r v1alpha1.RetentionSpec) apiv1.Retention {
	return apiv1.Retention{LogsDays: new(int(r.LogsDays)), MetricsDays: new(int(r.MetricsDays)),
		BuildHistoryDays: new(int(r.BuildHistoryDays)), JobRunsDays: new(int(r.JobRunsDays))}
}

func cloneQuota(q *v1alpha1.TeamQuotaSpec) *v1alpha1.TeamQuotaSpec {
	if q == nil {
		return nil
	}
	c := *q
	return &c
}

func cloneRetention(r *v1alpha1.RetentionSpec) *v1alpha1.RetentionSpec {
	if r == nil {
		return nil
	}
	c := *r
	return &c
}

// JobRunsRetentionDays returns the job scheduler's history setting: the
// install's retention.jobRunsDays (PATCH /install, the chart's
// ployd.retention), or 0 when the install sets none (the scheduler then
// keeps its own default).
func JobRunsRetentionDays(install InstallConfig) func(context.Context) int {
	return func(ctx context.Context) int {
		info, err := install.Get(ctx)
		if err != nil || info.Retention == nil {
			return 0
		}
		return int(info.Retention.JobRunsDays)
	}
}
