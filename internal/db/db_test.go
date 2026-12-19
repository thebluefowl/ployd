// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package db_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/db/dbtest"
	"github.com/thebluefowl/ployd/migrations"
)

func ptr[T any](v T) *T { return &v }

func kek(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, envelope.KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

type fixture struct {
	store *db.Store
	keys  map[string][]byte
	url   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	url := dbtest.NewDatabase(t)
	ctx := context.Background()
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatal(err)
	}
	keys := map[string][]byte{"k1": kek(t)}
	ks, err := envelope.NewStaticKeys("k1", keys)
	if err != nil {
		t.Fatal(err)
	}
	s, err := db.Open(ctx, url, envelope.NewLocal(ks))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &fixture{store: s, keys: keys, url: url}
}

// must panics on err, which fails the test with a stack trace; it keeps the
// round-trip lines short (Go cannot spread a call's two results after t).
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s round trip:\n got  %#v\n want %#v", what, got, want)
	}
}

var idPattern = regexp.MustCompile(`^[a-z]+_[0-9a-z]{26}$`)

func TestRepositories(t *testing.T) {
	f := newFixture(t)
	s := f.store
	ctx := context.Background()

	// People.
	user := must(s.Users.Create(ctx, db.User{Email: ptr("Ada@Example.com"), Name: "Ada", GithubLogin: ptr("ada")}))
	if !strings.HasPrefix(user.ID, "usr_") || !idPattern.MatchString(user.ID) {
		t.Fatalf("user id %q", user.ID)
	}
	same(t, "user", must(s.Users.Get(ctx, user.ID)), user)
	same(t, "user by email", must(s.Users.GetByEmail(ctx, "ada@example.com")), user)
	same(t, "user by login", must(s.Users.GetByGithubLogin(ctx, "ADA")), user)
	user.Name, user.IsInstallAdmin = "Ada L.", true
	user = must(s.Users.Update(ctx, user))
	same(t, "user updated", must(s.Users.Get(ctx, user.ID)), user)
	if _, err := s.Users.Create(ctx, db.User{Email: ptr("ada@example.com"), Name: "dup"}); !errors.Is(err, db.ErrConflict) {
		t.Fatalf("duplicate email: %v", err)
	}
	if _, err := s.Users.Create(ctx, db.User{ID: "prj_01jf3v8k2m4n6p8r0s2t4v6x8z", Name: "x"}); !errors.Is(err, db.ErrInvalid) {
		t.Fatalf("wrong id prefix: %v", err)
	}
	if _, err := s.Users.Get(ctx, "usr_00000000000000000000000000"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("missing user: %v", err)
	}

	team := must(s.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme", Quota: map[string]any{"maxProjects": float64(10)}}))
	if team.Namespace != "ployd-t-acme" {
		t.Fatalf("namespace %q", team.Namespace)
	}
	same(t, "team", must(s.Teams.Get(ctx, team.ID)), team)
	same(t, "team by slug", must(s.Teams.GetBySlug(ctx, "acme")), team)
	team.Name = "Acme Inc"
	team = must(s.Teams.Update(ctx, team))
	teams, _, err := s.Teams.List(ctx, db.Page{})
	same(t, "team list", must(teams, err), []db.Team{team})
	other := must(s.Teams.Create(ctx, db.Team{Slug: "other", Name: "Other"}))

	devPerms := []string{"view", "deploy:preview", "rollback:preview"}
	owner := must(s.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: "Owner", Template: "owner",
		Permissions: []string{"view", "roles:manage", "members:manage"}}))
	dev := must(s.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: "Developer", Template: "developer", Permissions: devPerms}))
	custom := must(s.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: "Releaser", Permissions: devPerms}))
	otherRole := must(s.Roles.Create(ctx, db.Role{TeamID: other.ID, Name: "Owner", Template: "owner"}))
	same(t, "role", must(s.Roles.Get(ctx, dev.ID)), dev)
	same(t, "role permissions", dev.Permissions, devPerms)
	same(t, "custom by default", custom.Template, db.TemplateCustom)
	same(t, "role by template", must(s.Roles.GetByTemplate(ctx, team.ID, "owner")), owner)
	if otherRole.Permissions == nil {
		t.Fatal("nil permissions not normalised to empty")
	}
	if _, err := s.Roles.GetByTemplate(ctx, team.ID, db.TemplateCustom); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("custom is not a template: %v", err)
	}
	custom.Permissions = append(custom.Permissions, "deploy:production")
	custom = must(s.Roles.Update(ctx, custom))
	same(t, "role updated", must(s.Roles.Get(ctx, custom.ID)), custom)
	same(t, "roles of team", must(s.Roles.ListByTeam(ctx, team.ID)), []db.Role{owner, dev, custom})
	if _, err := s.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: "Developer"}); !errors.Is(err, db.ErrConflict) {
		t.Fatalf("duplicate role name: %v", err)
	}
	if _, err := s.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: "Owner 2", Template: "owner"}); !errors.Is(err, db.ErrConflict) {
		t.Fatalf("second owner template role: %v", err)
	}
	if _, err := s.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: "Admin", Template: "admin"}); err == nil {
		t.Fatal("unknown template accepted")
	}

	m := must(s.Memberships.Add(ctx, user.ID, team.ID, owner.ID, nil))
	same(t, "membership", must(s.Memberships.Get(ctx, user.ID, team.ID)), m)
	same(t, "all projects", m.ProjectIDs, []string{})
	if _, err := s.Memberships.Add(ctx, user.ID, team.ID, dev.ID, nil); !errors.Is(err, db.ErrConflict) {
		t.Fatalf("second role in one team: %v", err)
	}
	if _, err := s.Memberships.Add(ctx, user.ID, other.ID, owner.ID, nil); !errors.Is(err, db.ErrReferenced) {
		t.Fatalf("role of another team: %v", err)
	}
	must(s.Memberships.Add(ctx, user.ID, other.ID, otherRole.ID, []string{"prj_01jf3v8k2m4n6p8r0s2t4v6x8z"}))
	member := must(s.Memberships.GetMember(ctx, user.ID, team.ID))
	same(t, "member user", member.User, user)
	same(t, "member role", member.Role, owner)
	same(t, "member projects", member.ProjectIDs, []string{})
	same(t, "limited member", must(s.Memberships.GetMember(ctx, user.ID, other.ID)).ProjectIDs, []string{"prj_01jf3v8k2m4n6p8r0s2t4v6x8z"})
	same(t, "members", len(must(s.Memberships.ListByTeam(ctx, team.ID))), 1)
	same(t, "memberships of user", len(must(s.Memberships.ListByUser(ctx, user.ID))), 2)
	same(t, "teams of user", len(must(s.Teams.ListForUser(ctx, user.ID))), 2)
	m = must(s.Memberships.SetRole(ctx, user.ID, team.ID, custom.ID, []string{"prj_a"}))
	same(t, "role changed", m.RoleID, custom.ID)
	same(t, "projects changed", m.ProjectIDs, []string{"prj_a"})
	same(t, "count by role", must(s.Memberships.CountByRole(ctx, custom.ID)), 1)
	if err := s.Roles.Delete(ctx, custom.ID); !errors.Is(err, db.ErrReferenced) {
		t.Fatalf("delete role in use: %v", err)
	}
	must(s.Memberships.SetRole(ctx, user.ID, team.ID, owner.ID, nil))
	// A default-template role nobody holds may be deleted (only the
	// roles:manage guard and no-escalation are rules, in internal/authz).
	spare := must(s.Roles.Create(ctx, db.Role{TeamID: team.ID, Name: "Viewer", Template: "viewer", Permissions: []string{"view"}}))
	check(t, s.Roles.Delete(ctx, spare.ID))

	hash := sha256.Sum256([]byte("pld_secret"))
	tok := must(s.Tokens.Create(ctx, db.APIToken{TeamID: team.ID, Name: "ci", Prefix: "pld_se", Hash: hash[:],
		RoleID: dev.ID, CreatedBy: &user.ID, ExpiresAt: ptr(time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond))}))
	same(t, "token", must(s.Tokens.Get(ctx, tok.ID)), tok)
	same(t, "token by hash", must(s.Tokens.GetByHash(ctx, hash[:])), tok)
	check(t, s.Tokens.Touch(ctx, tok.ID, time.Now()))
	if got := must(s.Tokens.ListByTeam(ctx, team.ID)); len(got) != 1 || got[0].LastUsedAt == nil {
		t.Fatalf("token list %+v", got)
	}
	if _, err := s.Tokens.Create(ctx, db.APIToken{TeamID: other.ID, Name: "x", Hash: []byte("h"), RoleID: dev.ID}); !errors.Is(err, db.ErrReferenced) {
		t.Fatalf("token with another team's role: %v", err)
	}
	check(t, s.Tokens.Delete(ctx, tok.ID))

	// Settings.
	same(t, "default settings", must(s.Settings.Get(ctx)), db.DefaultInstallSettings())
	set := db.DefaultInstallSettings()
	set.MainDomain, set.MaxPreviews = ptr("apps.acme.com"), 3
	set.SignIn = db.SignInRules{GithubOrganizations: []string{"acme"}}
	set.OIDC = map[string]any{"issuer": "https://id.acme.com", "clientId": "ployd"}
	set.OIDCClientSecret = "oidc-client-secret-xyz"
	set = must(s.Settings.Put(ctx, set))
	same(t, "settings", must(s.Settings.Get(ctx)), set)
	set.MaxPreviews = 4
	set = must(s.Settings.Put(ctx, set))
	same(t, "settings updated", must(s.Settings.Get(ctx)), set)

	// Projects and deploys.
	p := db.NewProject(team.ID, "web", "Web", "acme", "web", 42, "main")
	p.Framework = ptr("vite")
	p = must(s.Projects.Create(ctx, p))
	same(t, "project", must(s.Projects.Get(ctx, p.ID)), p)
	same(t, "project by slug", must(s.Projects.GetBySlug(ctx, "web")), p)
	same(t, "projects by repo", must(s.Projects.ListByRepo(ctx, 42, "ACME", "web")), []db.Project{p})
	p.PreviewMode, p.PreviewBranch, p.RuntimePublicEnv = "branch", ptr("staging"), true
	p = must(s.Projects.Update(ctx, p))
	same(t, "project updated", must(s.Projects.Get(ctx, p.ID)), p)
	check(t, s.Projects.SetAutoDeployPaused(ctx, p.ID, true))
	if !must(s.Projects.Get(ctx, p.ID)).AutoDeployPaused {
		t.Fatal("auto deploy not paused")
	}
	if err := s.Teams.Delete(ctx, team.ID); !errors.Is(err, db.ErrReferenced) {
		t.Fatalf("delete team with projects: %v", err)
	}

	prod := must(s.Environments.Create(ctx, db.Environment{ProjectID: p.ID, Kind: "production", RefBranch: ptr("main"), Hostname: "web.apps.acme.com"}))
	same(t, "environment", must(s.Environments.Get(ctx, prod.ID)), prod)
	same(t, "env by hostname", must(s.Environments.GetByHostname(ctx, "web.apps.acme.com")), prod)
	same(t, "production env", must(s.Environments.GetProduction(ctx, p.ID)), prod)
	if _, err := s.Environments.Create(ctx, db.Environment{ProjectID: p.ID, Kind: "production", Hostname: "x.apps.acme.com"}); !errors.Is(err, db.ErrConflict) {
		t.Fatalf("second production: %v", err)
	}
	prev := must(s.Environments.Create(ctx, db.Environment{ProjectID: p.ID, Kind: "preview", RefBranch: ptr("feat"), RefPR: ptr(7), Hostname: "web-pr-7.apps.acme.com"}))
	same(t, "environments", must(s.Environments.ListByProject(ctx, p.ID)), []db.Environment{prod, prev})

	sha := strings.Repeat("ab", 20)
	b := must(s.Builds.Create(ctx, db.Build{ProjectID: p.ID, CommitSHA: sha, Branch: "main", Trigger: "push", TriggeredBy: ptr("ada"), BuildKey: ptr("k")}))
	same(t, "build", must(s.Builds.Get(ctx, b.ID)), b)
	check(t, s.Builds.Start(ctx, b.ID, time.Now()))
	b = must(s.Builds.Finish(ctx, b.ID, db.BuildResult{Status: "succeeded", FinishedAt: time.Now(), ImageDigest: ptr("sha256:abc")}))
	same(t, "build finished", must(s.Builds.Get(ctx, b.ID)), b)
	if b.StartedAt == nil || b.Status != "succeeded" {
		t.Fatalf("build %+v", b)
	}
	if _, err := s.Builds.Create(ctx, db.Build{ProjectID: p.ID, CommitSHA: "nothex", Branch: "x", Trigger: "push"}); !errors.Is(err, db.ErrInvalid) {
		t.Fatalf("bad sha: %v", err)
	}
	b2 := must(s.Builds.Create(ctx, db.Build{ProjectID: p.ID, CommitSHA: sha, Branch: "main", Trigger: "manual"}))
	b3 := must(s.Builds.Create(ctx, db.Build{ProjectID: p.ID, CommitSHA: sha, Branch: "main", Trigger: "manual"}))
	check(t, s.Builds.SetStatus(ctx, b3.ID, "cancelled"))
	page1, cur, err := s.Builds.ListByProject(ctx, p.ID, db.Page{Limit: 2})
	if err != nil || len(page1) != 2 || page1[0].ID != b3.ID || page1[1].ID != b2.ID || cur != b2.ID {
		t.Fatalf("page 1: %v %v %q", page1, err, cur)
	}
	page2, cur, err := s.Builds.ListByProject(ctx, p.ID, db.Page{After: cur, Limit: 2})
	if err != nil || len(page2) != 1 || page2[0].ID != b.ID || cur != "" {
		t.Fatalf("page 2: %v %v %q", page2, err, cur)
	}

	rel := must(s.Releases.Create(ctx, db.Release{EnvironmentID: prod.ID, BuildID: &b.ID, Source: "deploy", Workload: "spa",
		ResolvedConfig: map[string]any{"build": map[string]any{"command": "pnpm build"}}, EnvSnapshotHash: ptr("h1"), CreatedBy: &user.ID}))
	same(t, "release", must(s.Releases.Get(ctx, rel.ID)), rel)
	check(t, s.Environments.SetCurrentRelease(ctx, prod.ID, rel.ID))
	check(t, s.Environments.SetState(ctx, prod.ID, "running"))
	check(t, s.Environments.TouchRequest(ctx, prod.ID, time.Now()))
	if e := must(s.Environments.Get(ctx, prod.ID)); *e.CurrentReleaseID != rel.ID || e.State != "running" || e.LastRequestAt == nil {
		t.Fatalf("environment %+v", e)
	}
	rb := must(s.Releases.Create(ctx, db.Release{EnvironmentID: prod.ID, BuildID: &b.ID, Source: "rollback", RolledBackFrom: &rel.ID, Workload: "spa"}))
	check(t, s.Releases.SetPinned(ctx, rel.ID, true))
	rels, _, err := s.Releases.ListByEnvironment(ctx, prod.ID, db.Page{})
	if err != nil || len(rels) != 2 || rels[0].ID != rb.ID || !rels[1].Pinned {
		t.Fatalf("releases %+v %v", rels, err)
	}

	dom := must(s.Domains.Create(ctx, db.Domain{ProjectID: p.ID, EnvironmentID: prod.ID, Hostname: "www.acme.com", OwnershipValue: "tok"}))
	same(t, "domain", must(s.Domains.Get(ctx, dom.ID)), dom)
	check(t, s.Domains.SetState(ctx, dom.ID, "verified", "issued", nil, time.Now()))
	dom = must(s.Domains.GetByHostname(ctx, "www.acme.com"))
	same(t, "domains", must(s.Domains.ListByProject(ctx, p.ID)), []db.Domain{dom})
	if dom.TLSState != "issued" {
		t.Fatalf("domain %+v", dom)
	}

	hh := sha256.Sum256([]byte("hook"))
	hook := must(s.DeployHooks.Create(ctx, db.DeployHook{ProjectID: p.ID, Name: "cms", Branch: "main", Hash: hh[:], CreatedBy: &user.ID}))
	same(t, "hook", must(s.DeployHooks.GetByHash(ctx, hh[:])), hook)
	same(t, "hooks", must(s.DeployHooks.ListByProject(ctx, p.ID)), []db.DeployHook{hook})
	check(t, s.DeployHooks.Delete(ctx, hook.ID))

	sl := must(s.ShareLinks.Create(ctx, db.ShareLink{EnvironmentID: prev.ID, CreatedBy: &user.ID, ExpiresAt: time.Now().Add(time.Hour)}))
	same(t, "share link", must(s.ShareLinks.Get(ctx, sl.ID)), sl)
	check(t, s.ShareLinks.Revoke(ctx, sl.ID, time.Now()))
	if must(s.ShareLinks.Get(ctx, sl.ID)).RevokedAt == nil {
		t.Fatal("not revoked")
	}

	// Jobs.
	job := must(s.Jobs.Create(ctx, db.Job{ProjectID: p.ID, Name: "nightly", Type: "http", Schedule: ptr("0 3 * * *"), Path: ptr("/api/cron"), Enabled: true}))
	same(t, "job", must(s.Jobs.Get(ctx, job.ID)), job)
	job.Retries = 2
	job = must(s.Jobs.Update(ctx, job))
	same(t, "jobs", must(s.Jobs.ListByProject(ctx, p.ID)), []db.Job{job})
	same(t, "enabled jobs", must(s.Jobs.ListEnabled(ctx)), []db.Job{job})
	run := must(s.JobRuns.Create(ctx, db.JobRun{JobID: job.ID, ReleaseID: &rel.ID, Trigger: "schedule"}))
	same(t, "job run", must(s.JobRuns.Get(ctx, run.ID)), run)
	run.Status, run.FinishedAt, run.HTTPStatus = "succeeded", ptr(time.Now()), ptr(200)
	run = must(s.JobRuns.Finish(ctx, run))
	runs, _, err := s.JobRuns.ListByJob(ctx, job.ID, db.Page{})
	same(t, "job runs", must(runs, err), []db.JobRun{run})

	// Command job runs (WP-19b): a Kubernetes Job's run is recorded once.
	cj := must(s.Jobs.Create(ctx, db.Job{ProjectID: p.ID, Name: "backfill", Type: "command", Command: ptr("npm run x"), Enabled: true}))
	kr, created, err := s.JobRuns.ClaimKubeJob(ctx, "uid-1", db.JobRun{JobID: cj.ID, Trigger: "schedule"})
	if err != nil || !created || kr.KubeJobUID == nil || *kr.KubeJobUID != "uid-1" || kr.Status != "running" {
		t.Fatalf("claim: %+v %v %v", kr, created, err)
	}
	again, created, err := s.JobRuns.ClaimKubeJob(ctx, "uid-1", db.JobRun{JobID: cj.ID, Trigger: "schedule"})
	if err != nil || created {
		t.Fatalf("claim again: %v %v", created, err)
	}
	same(t, "claimed run", again, kr)
	same(t, "running", must(s.JobRuns.Running(ctx, cj.ID)), []db.JobRun{kr})
	manual := must(s.JobRuns.Create(ctx, db.JobRun{JobID: cj.ID, Trigger: "manual"}))
	check(t, s.JobRuns.SetKubeJob(ctx, manual.ID, "uid-2", &rel.ID))
	check(t, s.JobRuns.SetKubeJob(ctx, manual.ID, "uid-3", nil)) // keeps the first
	manual = must(s.JobRuns.Get(ctx, manual.ID))
	if *manual.KubeJobUID != "uid-2" || *manual.ReleaseID != rel.ID {
		t.Fatalf("manual run: %+v", manual)
	}
	manual.Status, manual.FinishedAt, manual.ExitCode, manual.LogKey, manual.LogTail = "failed", ptr(time.Now()), ptr(2),
		ptr("logs/job-"+manual.ID+".txt"), ptr("boom\n")
	manual = must(s.JobRuns.Finish(ctx, manual))
	same(t, "finished command run", must(s.JobRuns.Get(ctx, manual.ID)), manual)

	// Workflows and alerts (minimal repositories).
	wf := must(s.Workflows.Create(ctx, db.Workflow{TeamID: team.ID, Name: "notify", Graph: map[string]any{"nodes": []any{"a"}}}))
	same(t, "workflow", must(s.Workflows.Get(ctx, wf.ID)), wf)
	wr := must(s.Workflows.CreateRun(ctx, db.WorkflowRun{WorkflowID: wf.ID, Input: map[string]any{"x": "y"}}))
	same(t, "workflow run", must(s.Workflows.GetRun(ctx, wr.ID)), wr)
	ar := must(s.Alerts.CreateRule(ctx, db.AlertRule{TeamID: team.ID, ProjectID: &p.ID, Name: "5xx", Expression: "rate5xx", Threshold: ptr(0.05), Enabled: true}))
	same(t, "alert rule", must(s.Alerts.GetRule(ctx, ar.ID)), ar)
	ae := must(s.Alerts.Fire(ctx, ar.ID, map[string]any{"value": 0.1}))
	check(t, s.Alerts.Resolve(ctx, ae.ID, time.Now()))
	// WP-20 b: a rule fires and resolves once per change; channel targets are sealed.
	if _, changed, err := s.Alerts.SetFiring(ctx, ar.ID, true, time.Now()); err != nil || !changed {
		t.Fatalf("fire: %v %v", changed, err)
	}
	if _, changed, err := s.Alerts.SetFiring(ctx, ar.ID, true, time.Now()); err != nil || changed {
		t.Fatalf("fire again: %v %v", changed, err)
	}
	if r, changed, err := s.Alerts.SetFiring(ctx, ar.ID, false, time.Now()); err != nil || !changed || r.FiringSince != nil {
		t.Fatalf("resolve: %v %v", changed, err)
	}
	ch := must(s.Alerts.CreateChannel(ctx, db.NotificationChannel{TeamID: team.ID, Name: "ops", Kind: "webhook", Target: "https://hooks.example/x"}))
	if got := must(s.Alerts.GetChannel(ctx, ch.ID)); got.Target != "https://hooks.example/x" {
		t.Fatalf("channel target %q", got.Target)
	}

	// Cascade.
	check(t, s.Projects.Delete(ctx, p.ID))
	if _, err := s.Builds.Get(ctx, b.ID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("build survived project delete: %v", err)
	}
	check(t, s.Users.Delete(ctx, user.ID))
}

func TestSecretColumnsAreEncrypted(t *testing.T) {
	f := newFixture(t)
	s := f.store
	ctx := context.Background()
	team := must(s.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"}))
	p := must(s.Projects.Create(ctx, db.NewProject(team.ID, "web", "Web", "acme", "web", 1, "main")))

	const secret = "sk_live_TOPSECRET_value_123"
	v := must(s.EnvVars.Create(ctx, db.EnvVar{ProjectID: p.ID, Key: "STRIPE_KEY", Kind: "runtime", Scope: "production", Value: secret}))
	got := must(s.EnvVars.Get(ctx, v.ID))
	if got.Value != "" {
		t.Fatal("Get revealed the value")
	}
	v.Value = ""
	same(t, "env var", got, v)
	if w := must(s.EnvVars.GetWithValue(ctx, v.ID)); w.Value != secret {
		t.Fatalf("revealed %q", w.Value)
	}
	must(s.EnvVars.Create(ctx, db.EnvVar{ProjectID: p.ID, Key: "STRIPE_KEY", Kind: "runtime", Scope: "preview", Value: "sk_test"}))
	if _, err := s.EnvVars.Create(ctx, db.EnvVar{ProjectID: p.ID, Key: "STRIPE_KEY", Kind: "runtime", Scope: "preview", Value: "x"}); !errors.Is(err, db.ErrConflict) {
		t.Fatalf("duplicate key/scope: %v", err)
	}
	if n := len(must(s.EnvVars.ListByProject(ctx, p.ID))); n != 2 {
		t.Fatalf("list %d", n)
	}
	all := must(s.EnvVars.ListWithValues(ctx, p.ID))
	// Ordered by key, then scope: preview before production.
	if all[1].Value != secret || all[0].Value != "sk_test" {
		t.Fatalf("values %+v", all)
	}
	upd := must(s.EnvVars.Update(ctx, v.ID, secret+"_v2", "build", nil))
	if must(s.EnvVars.GetWithValue(ctx, upd.ID)).Value != secret+"_v2" {
		t.Fatal("update lost")
	}

	const dbURL = "postgres://app:Hunter2Password@db.internal/app"
	conn := must(s.DBConnections.Create(ctx, db.DBConnection{TeamID: team.ID, Name: "main", Engine: "postgres", URL: dbURL}, false))
	same(t, "db connection", must(s.DBConnections.GetWithSecrets(ctx, conn.ID)), conn)
	check(t, s.DBConnections.RecordCheck(ctx, conn.ID, true, nil, time.Now()))
	if l := must(s.DBConnections.ListByTeam(ctx, team.ID)); len(l) != 1 || l[0].URL != "" || l[0].LastCheckOK == nil {
		t.Fatalf("list %+v", l)
	}
	rest := must(s.DBConnections.Create(ctx, db.DBConnection{TeamID: team.ID, Name: "cache", Engine: "redis_rest",
		URL: "https://cache.example.com", Token: "TOPSECRET_token"}, true))
	if !rest.HasToken || rest.CheckRequestedAt == nil {
		t.Fatalf("rest %+v", rest)
	}
	pend := must(s.DBConnections.PendingChecks(ctx, 10))
	if len(pend) != 1 || pend[0].Token != "TOPSECRET_token" || pend[0].Namespace != team.Namespace {
		t.Fatalf("pending %+v", pend)
	}
	// A result for an older request does not clear a newer one.
	if wrote := must(s.DBConnections.FinishCheck(ctx, rest.ID, rest.CheckRequestedAt.Add(-time.Second), true, "", time.Now())); wrote {
		t.Fatal("stale result written")
	}
	if wrote := must(s.DBConnections.FinishCheck(ctx, rest.ID, *rest.CheckRequestedAt, true, "ok", time.Now())); !wrote {
		t.Fatal("result not written")
	}
	if n := len(must(s.DBConnections.PendingChecks(ctx, 10))); n != 0 {
		t.Fatalf("%d still pending", n)
	}
	link := must(s.DBConnections.CreateLink(ctx, db.ProjectDBLink{ProjectID: p.ID, DBConnectionID: conn.ID, EnvVarName: "DATABASE_URL", Scope: "production"}))
	same(t, "db links", must(s.DBConnections.LinksByProject(ctx, p.ID)), []db.ProjectDBLink{link})
	if _, err := s.DBConnections.CreateLink(ctx, db.ProjectDBLink{ProjectID: p.ID, DBConnectionID: rest.ID, EnvVarName: "DATABASE_URL", Scope: "production"}); !errors.Is(err, db.ErrConflict) {
		t.Fatalf("second DATABASE_URL in production: %v", err)
	}
	if v := must(s.DBConnections.LinkedValues(ctx, p.ID)); len(v) != 1 || v[0].URL != dbURL {
		t.Fatalf("linked %+v", v)
	}
	check(t, s.DBConnections.DeleteLink(ctx, link.ID))
	must(s.DBConnections.CreateLink(ctx, db.ProjectDBLink{ProjectID: p.ID, DBConnectionID: rest.ID, EnvVarName: "KV_URL", Scope: "preview"}))

	set := db.DefaultInstallSettings()
	set.OIDCClientSecret = "oidc_TOPSECRET_client"
	must(s.Settings.Put(ctx, set))

	// The raw table bytes never hold the plaintext: read whole rows as text
	// and the sealed columns as bytes.
	for _, q := range []string{`SELECT t::text FROM env_vars t`, `SELECT t::text FROM db_connections t`, `SELECT t::text FROM install_settings t`} {
		rows := must(s.Pool.Query(ctx, q))
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			for _, needle := range []string{"TOPSECRET", "sk_test", "Hunter2Password"} {
				if strings.Contains(row, needle) {
					t.Fatalf("%s: plaintext %q in raw row %s", q, needle, row)
				}
			}
		}
		rows.Close()
	}
	for _, q := range []string{`SELECT value_encrypted FROM env_vars`, `SELECT url_encrypted FROM db_connections`, `SELECT oidc_client_secret_encrypted FROM install_settings`} {
		rows := must(s.Pool.Query(ctx, q))
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			for _, needle := range []string{"TOPSECRET", "sk_test", "Hunter2"} {
				if bytes.Contains(raw, []byte(needle)) {
					t.Fatalf("%s: plaintext in sealed bytes", q)
				}
			}
			if id, err := envelope.KeyID(raw); err != nil || id != "k1" {
				t.Fatalf("%s: key id %q %v", q, id, err)
			}
		}
		rows.Close()
	}

	// A sealed value moved to another row does not open (AAD binds the row).
	if _, err := s.Pool.Exec(ctx, `UPDATE env_vars SET value_encrypted = (SELECT value_encrypted FROM env_vars WHERE id = $1) WHERE id <> $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnvVars.ListWithValues(ctx, p.ID); !errors.Is(err, envelope.ErrDecrypt) {
		t.Fatalf("swapped ciphertext opened: %v", err)
	}
	check(t, s.EnvVars.Delete(ctx, all[0].ID))

	// Rotation: a store with a new current key re-wraps values; a store with
	// only the new key then reads them.
	k2 := kek(t)
	both := must(envelope.NewStaticKeys("k2", map[string][]byte{"k1": f.keys["k1"], "k2": k2}))
	rot := db.New(s.Pool, envelope.NewLocal(both))
	if n := must(rot.EnvVars.Rewrap(ctx)); n != 1 {
		t.Fatalf("rewrapped %d", n)
	}
	only := must(envelope.NewStaticKeys("k2", map[string][]byte{"k2": k2}))
	if got := must(db.New(s.Pool, envelope.NewLocal(only)).EnvVars.GetWithValue(ctx, v.ID)); got.Value != secret+"_v2" {
		t.Fatalf("after rotation %q", got.Value)
	}

	if _, err := db.New(s.Pool, nil).EnvVars.Create(ctx, db.EnvVar{ProjectID: p.ID, Key: "K", Kind: "runtime", Scope: "preview", Value: "x"}); !errors.Is(err, db.ErrNoKeys) {
		t.Fatalf("no keys: %v", err)
	}
}

func TestEventsNotify(t *testing.T) {
	f := newFixture(t)
	s := f.store
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	got := make(chan string, 4)
	ready := make(chan struct{})
	lctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- s.ListenEvents(lctx, func() { close(ready) }, func(id string) error { got <- id; return nil })
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}

	teamID, prjID := db.NewID("team"), db.NewID("prj")
	e := must(s.Events.Insert(ctx, db.Event{Type: "build.started", TeamID: teamID, ProjectID: &prjID,
		Actor: db.EventActor{Type: "github", ID: "ada"}, Data: map[string]any{"buildId": db.NewID("bld"), "branch": "main"}}))
	if !regexp.MustCompile(`^evt_[0-9a-z]{26}$`).MatchString(e.ID) || e.Seq == 0 {
		t.Fatalf("event %+v", e)
	}
	same(t, "event", must(s.Events.Get(ctx, e.ID)), e)
	select {
	case id := <-got:
		if id != e.ID {
			t.Fatalf("notified %q, want %q", id, e.ID)
		}
	case <-ctx.Done():
		t.Fatal("no NOTIFY")
	}

	// An event in a rolled-back transaction is neither stored nor announced.
	errBoom := errors.New("boom")
	err := s.WithTx(ctx, func(r *db.Repos) error {
		if _, err := r.Events.Insert(ctx, db.Event{Type: "deploy.failed", TeamID: teamID, Actor: db.EventActor{Type: "system"}}); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatal(err)
	}
	e2 := must(s.Events.Insert(ctx, db.Event{Type: "deploy.succeeded", TeamID: teamID, Actor: db.EventActor{Type: "system"},
		Trigger: &db.EventTrigger{WorkflowRunID: "wfr_x", Depth: 1}}))
	select {
	case id := <-got:
		if id != e2.ID {
			t.Fatalf("notified %q, want %q (rolled-back event leaked?)", id, e2.ID)
		}
	case <-ctx.Done():
		t.Fatal("no NOTIFY")
	}
	list := must(s.Events.ListAfter(ctx, teamID, 0, 10))
	same(t, "events after", []string{list[0].ID, list[1].ID}, []string{e.ID, e2.ID})
	same(t, "events after seq", len(must(s.Events.ListAfter(ctx, teamID, e.Seq, 10))), 1)
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("listener: %v", err)
	}
}

func TestAuditIsAppendOnly(t *testing.T) {
	f := newFixture(t)
	s := f.store
	ctx := context.Background()
	teamID := db.NewID("team")
	a := must(s.Audit.Append(ctx, db.AuditEvent{ActorType: "user", ActorID: ptr("usr_x"), TeamID: &teamID,
		Action: "deploy", TargetType: "environment", TargetID: "env_x", Details: map[string]any{"scope": "production"}}))
	b := must(s.Audit.Append(ctx, db.AuditEvent{ActorType: "platform_admin", ActorID: ptr("root"), TeamID: &teamID, Action: "env_var.break_glass"}))
	same(t, "audit list", must(s.Audit.ListByTeam(ctx, teamID, 0, 10)), []db.AuditEvent{b, a})
	same(t, "audit before", must(s.Audit.ListByTeam(ctx, teamID, b.ID, 10)), []db.AuditEvent{a})
	for _, q := range []string{`UPDATE audit_events SET action = 'x'`, `DELETE FROM audit_events`, `TRUNCATE audit_events`} {
		if _, err := s.Pool.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestOutboxInSameTransaction(t *testing.T) {
	f := newFixture(t)
	s := f.store
	ctx := context.Background()
	team := must(s.Teams.Create(ctx, db.Team{Slug: "acme", Name: "Acme"}))

	errBoom := errors.New("boom")
	err := s.WithTx(ctx, func(r *db.Repos) error {
		p, err := r.Projects.Create(ctx, db.NewProject(team.ID, "gone", "Gone", "a", "b", 1, "main"))
		if err != nil {
			return err
		}
		if _, err := r.Outbox.Enqueue(ctx, "project", p.ID); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatal(err)
	}
	if _, err := s.Projects.GetBySlug(ctx, "gone"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("rolled-back project: %v", err)
	}

	var pid string
	if err := s.WithTx(ctx, func(r *db.Repos) error {
		p, err := r.Projects.Create(ctx, db.NewProject(team.ID, "web", "Web", "a", "b", 1, "main"))
		if err != nil {
			return err
		}
		pid = p.ID
		_, err = r.Outbox.Enqueue(ctx, "project", p.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Two reconcilers: the second skips the row the first holds.
	var claimed []db.OutboxEntry
	err = s.WithTx(ctx, func(r *db.Repos) error {
		var err error
		if claimed, err = r.Outbox.Claim(ctx, 10); err != nil {
			return err
		}
		if err := s.WithTx(ctx, func(r2 *db.Repos) error {
			other, err := r2.Outbox.Claim(ctx, 10)
			if len(other) != 0 {
				t.Errorf("second claimer got %+v", other)
			}
			return err
		}); err != nil {
			return err
		}
		ids := make([]int64, len(claimed))
		for i, c := range claimed {
			ids[i] = c.ID
		}
		return r.Outbox.MarkProcessed(ctx, ids...)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].Kind != "project" || claimed[0].ObjectID != pid {
		t.Fatalf("claimed %+v (the rolled-back entry must not exist)", claimed)
	}
	if left := must(s.Outbox.Claim(ctx, 10)); len(left) != 0 {
		t.Fatalf("left %+v", left)
	}
	if n := must(s.Outbox.DeleteProcessedBefore(ctx, time.Now().Add(time.Minute))); n != 1 {
		t.Fatalf("deleted %d", n)
	}
}

// A pool is DefaultMaxConns connections unless the URL says otherwise:
// pgxpool's own default (four on a small node) left ployd-api with none
// for requests once its LISTEN connections were taken.
func TestPoolSize(t *testing.T) {
	f := newFixture(t)
	if got := f.store.Pool.Config().MaxConns; got < db.DefaultMaxConns {
		t.Errorf("pool of %d connections, want at least %d", got, db.DefaultMaxConns)
	}
	sep := "?"
	if strings.Contains(f.url, "?") {
		sep = "&"
	}
	s, err := db.Open(context.Background(), f.url+sep+"pool_max_conns=3", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.Pool.Config().MaxConns; got != 3 {
		t.Errorf("pool_max_conns=3 gave %d", got)
	}
}
