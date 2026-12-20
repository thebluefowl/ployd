// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/db"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
	"github.com/thebluefowl/ployd/internal/metricsq"
)

// WP-22: usage, quotas and the audit log viewer.

type totalsSource struct{ metricsq.Source }

func (totalsSource) Totals(context.Context, string, []string, time.Duration) (metricsq.Totals, error) {
	return metricsq.Totals{CPUHours: 12, MemoryGiBHours: 30, Requests: 1000}, nil
}

func usageItem(t *testing.T, u apiv1.TeamUsage, key string) apiv1.UsageItem {
	t.Helper()
	for _, it := range u.Items {
		if string(it.Key) == key {
			return it
		}
	}
	t.Fatalf("no usage item %s in %+v", key, u.Items)
	return apiv1.UsageItem{}
}

// A team's usage lists build minutes against the limit with a warning at
// 80%, the queued builds with their reason, and says why metrics are absent
// without Prometheus.
func TestTeamUsage(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	root := e.platformAdmin()
	team := defaultTeam(t, alice)
	if code, b := root.do("PUT", "/teams/"+team.Id+"/quota", apiv1.TeamQuota{BuildMinutes: new(10), ConcurrentBuilds: new(2)}, nil); code != http.StatusOK {
		t.Fatalf("PUT quota: %d %s", code, b)
	}
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	p := e.createProject(alice, team.Id, repo, inst)
	// 9 of 10 minutes used; one build waits.
	for i, q := range []string{
		`UPDATE builds SET status = 'succeeded', started_at = now() - interval '10 minutes', finished_at = now() - interval '1 minute' WHERE id = $1`,
		`UPDATE builds SET queue_reason = 'build-minute limit reached' WHERE id = $1`,
	} {
		b, err := e.store.Builds.Create(e.ctx, db.Build{ProjectID: p.Id, CommitSHA: fakegh.RandomSHA(), Branch: "main" + string(rune('a'+i)), Trigger: "push"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Pool.Exec(e.ctx, q, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	var u apiv1.TeamUsage
	if code, b := alice.do("GET", "/teams/"+team.Id+"/usage", nil, &u); code != http.StatusOK {
		t.Fatalf("GET usage: %d %s", code, b)
	}
	bm := usageItem(t, u, "build_minutes")
	if bm.Used == nil || *bm.Used < 8.9 || *bm.Limit != 10 || !bm.Warning || *bm.Percent < 80 {
		t.Fatalf("build minutes: %+v", bm)
	}
	if cpu := usageItem(t, u, "cpu_hours"); cpu.UnavailableReason == nil || cpu.Used != nil {
		t.Fatalf("cpu without Prometheus: %+v", cpu)
	}
	if st := usageItem(t, u, "storage"); st.UnavailableReason == nil {
		t.Fatalf("storage outside a cluster: %+v", st)
	}
	if len(u.QueuedBuilds) != 1 || u.QueuedBuilds[0].QueueReason == nil {
		t.Fatalf("queued builds: %+v", u.QueuedBuilds)
	}
	// A token of another team cannot read it (bob would join this team).
	var other apiv1.Team
	if code, b := root.do("POST", "/teams", apiv1.TeamCreate{Slug: "other", Name: "Other"}, &other); code != http.StatusCreated {
		t.Fatalf("create team: %d %s", code, b)
	}
	if code, _ := e.teamToken(other.Id, "viewer", []string{"view"}).do("GET", "/teams/"+team.Id+"/usage", nil, nil); code != http.StatusNotFound {
		t.Fatalf("other team's usage: %d", code)
	}
}

// With Prometheus and a cluster the metric totals and the namespace quota
// are reported.
func TestTeamUsageWithMetricsAndQuota(t *testing.T) {
	e := newEnvWith(t, func(c *apiserver.Config) {
		c.Metrics = totalsSource{}
		c.QuotaUsed = func(context.Context, string) (map[string]string, error) {
			return map[string]string{"requests.storage": "10Gi", "pods": "3"}, nil
		}
	})
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	var u apiv1.TeamUsage
	if code, b := alice.do("GET", "/teams/"+team.Id+"/usage", nil, &u); code != http.StatusOK {
		t.Fatalf("GET usage: %d %s", code, b)
	}
	if cpu := usageItem(t, u, "cpu_hours"); cpu.Used == nil || *cpu.Used != 12 || cpu.UnavailableReason != nil {
		t.Fatalf("cpu: %+v", cpu)
	}
	if st := usageItem(t, u, "storage"); st.Used == nil || *st.Used != 10 || *st.Limit != 50 || *st.Percent != 20 {
		t.Fatalf("storage: %+v", st)
	}
	if pods := usageItem(t, u, "pods"); *pods.Used != 3 || *pods.Limit != 100 {
		t.Fatalf("pods: %+v", pods)
	}
}

// The audit log is for platform admins, filters and pages.
func TestAuditLogViewer(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	root := e.platformAdmin()
	team := defaultTeam(t, alice)
	if code, _ := alice.do("GET", "/admin/audit", nil, nil); code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", code)
	}
	if code, b := root.do("PUT", "/teams/"+team.Id+"/quota", apiv1.TeamQuota{BuildMinutes: new(5)}, nil); code != http.StatusOK {
		t.Fatalf("PUT quota: %d %s", code, b)
	}
	var log apiv1.AuditLog
	if code, b := root.do("GET", "/admin/audit?action=team.quota.update&team="+team.Id, nil, &log); code != http.StatusOK {
		t.Fatalf("filtered: %d %s", code, b)
	}
	if len(log.Items) != 1 || log.Items[0].Action != "team.quota.update" || log.Items[0].ActorId == nil {
		t.Fatalf("filtered log: %+v", log.Items)
	}
	// Paging: one entry per page, walking back to the start.
	seen := 0
	cursor := ""
	for range 100 {
		path := "/admin/audit?limit=1"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		var page apiv1.AuditLog
		if code, b := root.do("GET", path, nil, &page); code != http.StatusOK || len(page.Items) > 1 {
			t.Fatalf("page: %d %s", code, b)
		}
		seen += len(page.Items)
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if want := e.count(`SELECT count(*) FROM audit_events`); seen != want {
		t.Fatalf("paged %d entries, table has %d", seen, want)
	}
	if code, _ := root.do("GET", "/admin/audit?cursor=nope", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("bad cursor: %d", code)
	}
	if code, _ := root.do("GET", "/admin/audit?from=2999-01-01T00:00:00Z", nil, &log); code != http.StatusOK || len(log.Items) != 0 {
		t.Fatalf("future range: %d %+v", code, log.Items)
	}
}
