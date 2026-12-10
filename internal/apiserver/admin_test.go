// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
	"github.com/thebluefowl/ployd/internal/teamquota"
)

// WP-18 c: the platform admin area.

func (e *env) platformAdmin() *client {
	e.t.Helper()
	e.gh.AddUser(fakegh.User{Login: "root"})
	root := e.browser()
	root.signIn("root", "/")
	return root
}

// Install settings take quotas and retention, persist them (PloydConfig
// and install_settings) and answer them back; bad values are refused;
// only platform admins write.
func TestInstallSettingsQuotaAndRetention(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	root := e.platformAdmin()

	var st apiv1.InstallSettings
	alice.do("GET", "/install", nil, &st)
	if st.TeamQuota == nil || *st.TeamQuota.Cpu != teamquota.Builtin.CPU || st.Retention == nil || *st.Retention.LogsDays != 14 ||
		*st.Retention.JobRunsDays != 30 {
		t.Fatalf("defaults: %+v %+v", st.TeamQuota, st.Retention)
	}
	upd := apiv1.InstallSettingsUpdate{
		MainDomain: new("apps.acme.test"), PreviewDomain: new("acme-preview.test"), MaxPreviews: new(4),
		PreviewIdleMinutes: new(20), PreviewWhenFull: new(apiv1.InstallSettingsUpdatePreviewWhenFull("queue")),
		TeamQuota: &apiv1.TeamQuota{Cpu: new("4"), Memory: new("8Gi"), Pods: new(40)},
		Retention: &apiv1.Retention{LogsDays: new(7), JobRunsDays: new(10)},
	}
	if code, _ := alice.do("PATCH", "/install", upd, nil); code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", code)
	}
	if code, b := root.do("PATCH", "/install", upd, &st); code != http.StatusOK {
		t.Fatalf("admin: %d %s", code, b)
	}
	if *st.TeamQuota.Cpu != "4" || *st.TeamQuota.Memory != "8Gi" || *st.TeamQuota.Pods != 40 ||
		*st.TeamQuota.Storage != teamquota.Builtin.Storage || *st.Retention.LogsDays != 7 || *st.Retention.MetricsDays != 30 ||
		*st.MainDomain != "apps.acme.test" || *st.PreviewDomain != "acme-preview.test" || st.MaxPreviews != 4 ||
		st.PreviewIdleMinutes != 20 || *st.PreviewWhenFull != "queue" {
		t.Fatalf("after PATCH: %+v", st)
	}
	// Persisted: the PloydConfig holds them (only what was set) ...
	info, _ := e.install.Get(e.ctx)
	if info.TeamQuota == nil || info.TeamQuota.CPU != "4" || info.TeamQuota.Storage != "" || info.Retention.JobRunsDays != 10 {
		t.Fatalf("PloydConfig: %+v %+v", info.TeamQuota, info.Retention)
	}
	// ... install_settings mirrors it ...
	row, err := e.store.Settings.Get(e.ctx)
	if err != nil || row.MaxPreviews != 4 || row.PreviewWhenFull != "queue" || row.PreviewDomain == nil {
		t.Fatalf("install_settings: %+v %v", row, err)
	}
	// ... and the job scheduler's history follows retention.jobRunsDays.
	if d := apiserver.JobRunsRetentionDays(e.install)(e.ctx); d != 10 {
		t.Fatalf("job runs retention %d", d)
	}
	// A second PATCH changes only what it names.
	if code, b := root.do("PATCH", "/install", apiv1.InstallSettingsUpdate{TeamQuota: &apiv1.TeamQuota{Storage: new("20Gi")}}, &st); code != http.StatusOK ||
		*st.TeamQuota.Cpu != "4" || *st.TeamQuota.Storage != "20Gi" {
		t.Fatalf("partial PATCH: %d %s", code, b)
	}
	for _, bad := range []apiv1.InstallSettingsUpdate{
		{TeamQuota: &apiv1.TeamQuota{Cpu: new("lots")}},
		{TeamQuota: &apiv1.TeamQuota{Memory: new("-1Gi")}},
		{TeamQuota: &apiv1.TeamQuota{DefaultMemoryRequest: new("1Gi"), DefaultMemoryLimit: new("512Mi")}},
		{Retention: &apiv1.Retention{LogsDays: new(99999)}},
	} {
		if code, b := root.do("PATCH", "/install", bad, nil); code != http.StatusBadRequest {
			t.Errorf("bad %+v: %d %s", bad, code, b)
		}
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'install.update' AND actor_type = 'platform_admin'`); n != 2 {
		t.Fatalf("install.update audit entries %d", n)
	}
}

// No API call, by anyone, adds or removes a platform admin: the field is
// read-only in every request schema, PATCH /install ignores it, and no
// operation writes PloydConfig.spec.platformAdmins.
func TestNoAPIWritesPlatformAdmins(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	root := e.platformAdmin()
	body := map[string]any{"platformAdmins": []string{"mallory"}, "maxPreviews": 5}
	if code, b := root.do("PATCH", "/install", body, nil); code != http.StatusOK && code != http.StatusBadRequest {
		t.Fatalf("PATCH with platformAdmins: %d %s", code, b)
	}
	info, _ := e.install.Get(e.ctx)
	if len(info.PlatformAdmins) != 1 || info.PlatformAdmins[0] != "root" {
		t.Fatalf("platform admins changed: %v", info.PlatformAdmins)
	}
	// Every request body in the contract: none can carry platformAdmins
	// except as read-only.
	spec, err := apiv1.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			if op.RequestBody == nil || op.RequestBody.Value == nil {
				continue
			}
			for _, mt := range op.RequestBody.Value.Content {
				if mt.Schema == nil || mt.Schema.Value == nil {
					continue
				}
				if p, ok := mt.Schema.Value.Properties["platformAdmins"]; ok && (p.Value == nil || !p.Value.ReadOnly) {
					t.Errorf("%s %s accepts platformAdmins", method, path)
				}
			}
		}
	}
	// The users list shows who is one, from the PloydConfig list only.
	e.signedIn("alice")
	var users apiv1.AdminUserList
	if code, b := root.do("GET", "/users", nil, &users); code != http.StatusOK {
		t.Fatalf("GET /users: %d %s", code, b)
	}
	admins := map[string]bool{}
	for _, u := range users.Items {
		admins[deref(u.User.GithubLogin)] = *u.PlatformAdmin
	}
	if !admins["root"] || admins["alice"] {
		t.Fatalf("platformAdmin flags %v", admins)
	}
}

// Editing the PloydConfig list takes effect within 30 s: KubeInstall's
// cache never lives longer, and a change shows on the next read after it.
func TestPloydConfigAdminListTakesEffect(t *testing.T) {
	if got := (&apiserver.KubeInstall{TTL: time.Hour}).CacheTTL(); got > 30*time.Second {
		t.Fatalf("TTL %s is longer than 30 s", got)
	}
	if got := (&apiserver.KubeInstall{}).CacheTTL(); got > 30*time.Second {
		t.Fatalf("default TTL %s is longer than 30 s", got)
	}
	ctx := context.Background()
	pc := &v1alpha1.PloydConfig{ObjectMeta: metav1.ObjectMeta{Name: "ployd"},
		Spec: v1alpha1.PloydConfigSpec{PlatformAdmins: []string{"root"}}}
	cl := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(pc).Build()
	k := &apiserver.KubeInstall{Client: cl, TTL: 50 * time.Millisecond}
	if i, err := k.Get(ctx); err != nil || !i.IsPlatformAdmin("", "root") {
		t.Fatalf("%+v %v", i, err)
	}
	pc.Spec.PlatformAdmins = []string{"ops@acme.test"}
	if err := cl.Update(ctx, pc); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	i, err := k.Get(ctx)
	if err != nil || i.IsPlatformAdmin("", "root") || !i.IsPlatformAdmin("ops@acme.test", "") {
		t.Fatalf("after the edit: %+v %v", i.PlatformAdmins, err)
	}
	// Update (PATCH /install) never touches the list.
	i.PlatformAdmins = []string{"mallory"}
	i.MaxPreviews = 3
	if err := k.Update(ctx, i); err != nil {
		t.Fatal(err)
	}
	var got v1alpha1.PloydConfig
	if err := cl.Get(ctx, clientKey("ployd"), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Spec.PlatformAdmins, ",") != "ops@acme.test" || got.Spec.MaxPreviews != 3 {
		t.Fatalf("spec after Update: %+v", got.Spec)
	}
}

// The users list (platform admins only) shows every user with their teams;
// a team's quota is set by platform admins only, stored as overrides and
// queued for the operator (outbox kind "team").
func TestUsersAndTeamQuota(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	root := e.platformAdmin()

	if code, _ := alice.do("GET", "/users", nil, nil); code != http.StatusForbidden {
		t.Fatalf("non-admin GET /users: %d", code)
	}
	var users apiv1.AdminUserList
	root.do("GET", "/users?limit=1", nil, &users)
	if len(users.Items) != 1 || users.NextCursor == nil {
		t.Fatalf("first page: %+v", users)
	}
	var page2 apiv1.AdminUserList
	root.do("GET", "/users?limit=50&cursor="+*users.NextCursor, nil, &page2)
	all := append(users.Items, page2.Items...)
	var aliceRow *apiv1.AdminUser
	for i := range all {
		if deref(all[i].User.GithubLogin) == "alice" {
			aliceRow = &all[i]
		}
	}
	if aliceRow == nil || len(aliceRow.Teams) != 1 || aliceRow.Teams[0].Team.Id != team.Id || aliceRow.Teams[0].RoleName == "" {
		t.Fatalf("alice: %+v (all %d)", aliceRow, len(all))
	}

	q := apiv1.TeamQuota{Cpu: new("2"), Memory: new("4Gi"), MaxReplicas: new(3)}
	if code, _ := alice.do("PUT", "/teams/"+team.Id+"/quota", q, nil); code != http.StatusForbidden {
		t.Fatalf("non-admin PUT quota: %d", code)
	}
	if code, b := root.do("PUT", "/teams/"+team.Id+"/quota", apiv1.TeamQuota{Cpu: new("two")}, nil); code != http.StatusBadRequest {
		t.Fatalf("bad quota: %d %s", code, b)
	}
	if code, _ := root.do("PUT", "/teams/team_00000000000000000000000000/quota", q, nil); code != http.StatusNotFound {
		t.Fatalf("unknown team: %d", code)
	}
	// Creating the team queued its own row (WP-18 rbac); the quota change
	// queues one more.
	before := e.count(`SELECT count(*) FROM outbox WHERE kind = 'team' AND object_id = $1`, team.Id)
	var out apiv1.Team
	if code, b := root.do("PUT", "/teams/"+team.Id+"/quota", q, &out); code != http.StatusOK {
		t.Fatalf("PUT quota: %d %s", code, b)
	}
	if out.Quota == nil || *out.Quota.Cpu != "2" || *out.Quota.MaxReplicas != 3 || out.Quota.Pods != nil {
		t.Fatalf("team quota: %+v", out.Quota)
	}
	tm, _ := e.store.Teams.Get(e.ctx, team.Id)
	if got := teamquota.FromMap(tm.Quota); got.Memory != "4Gi" || got.MaxReplicas != 3 {
		t.Fatalf("stored: %v", tm.Quota)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = 'team' AND object_id = $1`, team.Id); n != before+1 {
		t.Fatalf("team outbox rows %d, want %d", n, before+1)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'team.quota.update' AND team_id = $1`, team.Id); n != 1 {
		t.Fatalf("audit %d", n)
	}
	var got apiv1.Team
	alice.do("GET", "/teams/"+team.Id, nil, &got)
	if got.Quota == nil || *got.Quota.Memory != "4Gi" {
		t.Fatalf("GET team: %+v", got.Quota)
	}
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func scheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func clientKey(name string) types.NamespacedName { return types.NamespacedName{Name: name} }
