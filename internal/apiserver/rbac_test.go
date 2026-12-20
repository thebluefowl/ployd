// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package apiserver_test

import (
	"crypto/sha256"
	"net/http"
	"slices"
	"strings"
	"testing"

	apiv1 "github.com/thebluefowl/ployd/internal/api/v1"
	"github.com/thebluefowl/ployd/internal/apiserver"
	"github.com/thebluefowl/ployd/internal/authz"
	"github.com/thebluefowl/ployd/internal/db"
	fakegh "github.com/thebluefowl/ployd/internal/fakes/github"
)

func sha(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

// fixture is one team with one of everything an operation can target.
type fixture struct {
	team    db.Team
	project db.Project
	env     db.Environment
	build   db.Build
	release db.Release
	envVar  db.EnvVar
	job     db.Job
	run     db.JobRun
	spare   db.Role // a custom role nobody holds
	user    db.User // a user outside the team
	inst    int64   // a GitHub App installation
	domain  db.Domain
	dbConn  db.DBConnection
	dbLink  db.ProjectDBLink
	wf      db.Workflow
	wfRun   db.WorkflowRun
	rule    db.AlertRule
	channel db.NotificationChannel
}

var fixtureN int

func (e *env) fixture() fixture {
	e.t.Helper()
	fixtureN++
	n := itoa(fixtureN)
	must := func(err error) {
		e.t.Helper()
		if err != nil {
			e.t.Fatal(err)
		}
	}
	var f fixture
	var err error
	f.team, err = e.store.Teams.Create(e.ctx, db.Team{Slug: "walk-" + n, Name: "Walk " + n})
	must(err)
	f.project, err = e.store.Projects.Create(e.ctx, db.NewProject(f.team.ID, "app-"+n, "App", "acme", "app-"+n, 1, "main"))
	must(err)
	f.env, err = e.store.Environments.Create(e.ctx, db.Environment{ProjectID: f.project.ID, Kind: "production",
		Hostname: "app-" + n + "." + mainDomain})
	must(err)
	f.build, err = e.store.Builds.Create(e.ctx, db.Build{ProjectID: f.project.ID, CommitSHA: fakegh.RandomSHA(),
		Branch: "main", Trigger: "push"})
	must(err)
	f.release, err = e.store.Releases.Create(e.ctx, db.Release{EnvironmentID: f.env.ID, BuildID: &f.build.ID,
		Source: "deploy", Workload: "spa"})
	must(err)
	must(e.store.Environments.SetCurrentRelease(e.ctx, f.env.ID, f.release.ID))
	f.envVar, err = e.store.EnvVars.Create(e.ctx, db.EnvVar{ProjectID: f.project.ID, Key: "SECRET", Kind: "runtime",
		Scope: "production", Value: "s3cret"})
	must(err)
	f.job, err = e.store.Jobs.Create(e.ctx, db.Job{ProjectID: f.project.ID, Name: "tick", Type: "http",
		Schedule: new("0 * * * *"), Path: new("/api/tick"), Enabled: true})
	must(err)
	f.run, err = e.store.JobRuns.Create(e.ctx, db.JobRun{JobID: f.job.ID, Trigger: "manual"})
	must(err)
	f.spare, err = e.store.Roles.Create(e.ctx, db.Role{TeamID: f.team.ID, Name: "Spare", Permissions: []string{"view"}})
	must(err)
	f.user, err = e.store.Users.Create(e.ctx, db.User{Name: "Outsider " + n})
	must(err)
	f.inst = e.gh.AddInstallation("acme", e.gh.AddRepo("acme", "app-"+n)).ID
	f.domain, err = e.store.Domains.Create(e.ctx, db.Domain{ProjectID: f.project.ID, EnvironmentID: f.env.ID,
		Hostname: "www.app-" + n + ".example.com", OwnershipValue: "token-" + n})
	must(err)
	f.dbConn, err = e.store.DBConnections.Create(e.ctx, db.DBConnection{TeamID: f.team.ID, Name: "main", Engine: "postgres",
		URL: "postgres://app:pw@db.example.com/app"}, false)
	must(err)
	f.dbLink, err = e.store.DBConnections.CreateLink(e.ctx, db.ProjectDBLink{ProjectID: f.project.ID,
		DBConnectionID: f.dbConn.ID, EnvVarName: "DATABASE_URL", Scope: "production"})
	must(err)
	f.wf, err = e.store.Workflows.Create(e.ctx, db.Workflow{TeamID: f.team.ID, Name: "w", Trigger: map[string]any{"type": "manual"}})
	must(err)
	f.wfRun, err = e.store.Workflows.CreateRun(e.ctx, db.WorkflowRun{WorkflowID: f.wf.ID})
	must(err)
	f.rule, err = e.store.Alerts.CreateRule(e.ctx, db.AlertRule{TeamID: f.team.ID, ProjectID: &f.project.ID,
		EnvironmentID: &f.env.ID, Name: "5xx", Expression: "error_rate", Threshold: new(0.05), Enabled: true})
	must(err)
	f.channel, err = e.store.Alerts.CreateChannel(e.ctx, db.NotificationChannel{TeamID: f.team.ID, Name: "ops",
		Kind: "webhook", Target: "https://hooks.example.com/x"})
	must(err)
	return f
}

// teamToken makes a team API token holding a new role with perms.
func (e *env) teamToken(teamID, name string, perms []string) *client {
	e.t.Helper()
	role, err := e.store.Roles.Create(e.ctx, db.Role{TeamID: teamID, Name: name, Permissions: perms})
	if err != nil {
		e.t.Fatal(err)
	}
	secret := "pld_" + strings.ReplaceAll(name, " ", "_") + "_" + teamID
	if _, err := e.store.Tokens.Create(e.ctx, db.APIToken{TeamID: teamID, Name: name, Hash: sha(secret),
		RoleID: role.ID}); err != nil {
		e.t.Fatal(err)
	}
	return e.bearer(secret)
}

// rootToken is a personal token of the platform admin "root".
func (e *env) rootToken() *client {
	e.t.Helper()
	u, err := e.store.Users.GetByGithubLogin(e.ctx, "root")
	if err != nil {
		u, err = e.store.Users.Create(e.ctx, db.User{Name: "Root", GithubLogin: new("root")})
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := e.store.UserTokens().Create(e.ctx, db.UserToken{UserID: u.ID, Name: "root",
			Hash: sha("pld_root_token")}); err != nil {
			e.t.Fatal(err)
		}
	}
	return e.bearer("pld_root_token")
}

func allPerms() []string {
	var out []string
	for _, i := range authz.Catalogue() {
		out = append(out, string(i.Permission))
	}
	return out
}

func without(ps []string, p string) []string {
	return slices.DeleteFunc(slices.Clone(ps), func(x string) bool { return x == p })
}

// Acceptance (WP-18b): every endpoint enforces the role table. Each
// operation of openapi.yaml that checks a team permission is called with a
// role that lacks exactly that permission (403; 404 for `view`, which hides
// that the object exists) and with a role that holds only it (and view):
// not 401/403/404. Platform-admin operations: 403 for a token holding every
// team permission, allowed for a platform admin. The break-glass reveal:
// secrets:<scope> of the variable. Each call gets a fresh team, so an
// allowed delete does not disturb the next.
func TestEveryOperationEnforcesTheRoleTable(t *testing.T) {
	e := newEnv(t)
	spec, err := apiv1.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for path, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			id := strings.ToLower(op.OperationID[:1]) + op.OperationID[1:]
			ph, _ := op.Extensions["x-ployd-phase"].(float64)
			if _, pending := apiserver.NotYet[id]; pending || int(ph) > apiserver.ReleasePhase {
				continue
			}
			perm, _ := op.Extensions["x-ployd-permission"].(string)
			if perm == "public" || perm == "authenticated" {
				continue
			}
			f := e.fixture()
			p := path
			for k, v := range map[string]string{"{team}": f.team.ID, "{project}": f.project.ID,
				"{environment}": f.env.ID, "{build}": f.build.ID, "{release}": f.release.ID,
				"{envVar}": f.envVar.ID, "{job}": f.job.ID, "{run}": f.run.ID, "{role}": f.spare.ID,
				"{user}": f.user.ID, "{installation}": itoa(int(f.inst)), "{domain}": f.domain.ID,
				"{dbConnection}": f.dbConn.ID, "{dbLink}": f.dbLink.ID,
				"{workflow}": f.wf.ID, "{workflowRun}": f.wfRun.ID,
				"{alertRule}": f.rule.ID,
				"{channel}":   f.channel.ID} {

				p = strings.ReplaceAll(p, k, v)
			}
			if strings.Contains(p, "{") {
				t.Errorf("%s %s: the walk has no fixture for a path parameter", method, path)
				continue
			}
			if strings.Contains(p, "?") {
				p = p[:strings.Index(p, "?")]
			}
			// Every fixture is production: the main branch and a
			// production-scoped variable.
			body := map[string]any{"scope": "production", "branch": "main", "commitSha": fakegh.RandomSHA(),
				"reason": "the role-table walk reads it", "dbConnectionId": f.dbConn.ID}
			if method == http.MethodGet || method == http.MethodDelete {
				body = nil
			}
			if id == "removeMember" {
				if _, err := e.store.Memberships.Add(e.ctx, f.user.ID, f.team.ID, f.spare.ID, nil); err != nil {
					t.Fatal(err)
				}
			}
			if id == "listEvents" || id == "streamEvents" {
				p += "?team=" + f.team.ID
			}
			needed := perm
			switch {
			case perm == "platform-admin":
				lack := e.teamToken(f.team.ID, "all", allPerms())
				if code, b := lack.do(method, p, body, nil); code != http.StatusForbidden {
					t.Errorf("%s (%s %s) by a non-admin holding every permission: %d %s", id, method, path, code, b)
				}
				if code, b := e.rootToken().do(method, p, body, nil); code == http.StatusForbidden ||
					code == http.StatusUnauthorized {
					t.Errorf("%s by a platform admin: %d %s", id, code, b)
				}
				checked++
				continue
			case perm == "break-glass":
				needed = string(authz.SecretsProduction)
			case strings.HasSuffix(perm, ":{env}"):
				needed = strings.TrimSuffix(perm, "{env}") + "production"
			}
			lacking := e.teamToken(f.team.ID, "lacking", without(allPerms(), needed))
			code, b := lacking.do(method, p, body, nil)
			want := http.StatusForbidden
			if needed == string(authz.View) {
				want = http.StatusNotFound
			}
			if code != want {
				t.Errorf("%s (%s %s) without %s: %d %s", id, method, path, needed, code, b)
			}
			granted := e.teamToken(f.team.ID, "granted", slices.Compact(slices.Sorted(slices.Values(
				[]string{"view", needed}))))
			code, b = granted.do(method, p, body, nil)
			if code == http.StatusForbidden || code == http.StatusUnauthorized || code == http.StatusNotFound {
				t.Errorf("%s (%s %s) with only %s: %d %s", id, method, path, needed, code, b)
			}
			checked++
		}
	}
	if checked < 40 {
		t.Fatalf("only %d operations checked", checked)
	}
	t.Logf("%d operations checked against the role table", checked)
}

// member adds a signed-in user to teamID with a role holding perms (and
// optionally limited to projects), and returns that role.
func (e *env) member(c *client, teamID, roleName string, perms []string, projects ...string) db.Role {
	e.t.Helper()
	var me apiv1.Me
	c.do("GET", "/me", nil, &me)
	role, err := e.store.Roles.Create(e.ctx, db.Role{TeamID: teamID, Name: roleName, Permissions: perms})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.store.Memberships.Get(e.ctx, me.User.Id, teamID); err == nil {
		_, err = e.store.Memberships.SetRole(e.ctx, me.User.Id, teamID, role.ID, projects)
		if err != nil {
			e.t.Fatal(err)
		}
	} else if _, err := e.store.Memberships.Add(e.ctx, me.User.Id, teamID, role.ID, projects); err != nil {
		e.t.Fatal(err)
	}
	return role
}

// Acceptance: a custom role with deploy:production but not
// secrets:production can deploy production and cannot change its env vars.
func TestReleaseManagerRole(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice") // Owner
	team := defaultTeam(t, alice)
	p := e.createProject(alice, team.Id, repo, inst)
	envRow, first, _ := e.seedReleases(p.Id)

	var role apiv1.Role
	if code, b := alice.do("POST", "/teams/"+team.Id+"/roles", apiv1.RoleCreate{Name: "Release manager",
		Permissions: []apiv1.PermissionName{"view", "deploy:production", "rollback:production", "promote"}}, &role); code != http.StatusCreated {
		t.Fatalf("create role: %d %s", code, b)
	}
	rm := e.signedIn("rita") // joins as Developer
	ru, _ := e.store.Users.GetByGithubLogin(e.ctx, "rita")
	if code, b := alice.do("PUT", "/teams/"+team.Id+"/members/"+ru.ID, map[string]any{"roleId": role.Id}, nil); code != http.StatusOK {
		t.Fatalf("assign role: %d %s", code, b)
	}
	// Deploys production (a manual build of the production branch, a
	// redeploy and a rollback of the production environment).
	if code, b := rm.do("POST", "/projects/"+p.Id+"/builds", map[string]string{"branch": "main",
		"commitSha": fakegh.RandomSHA()}, nil); code != http.StatusCreated {
		t.Fatalf("release manager deploying production: %d %s", code, b)
	}
	if code, b := rm.do("POST", "/environments/"+envRow.ID+"/rollback", map[string]string{"releaseId": first.ID}, nil); code != http.StatusCreated {
		t.Fatalf("release manager rolling back production: %d %s", code, b)
	}
	// Cannot touch production env vars, nor read a secret.
	if code, b := rm.do("POST", "/projects/"+p.Id+"/env-vars", map[string]any{"key": "API_KEY", "value": "x",
		"kind": "runtime", "scope": "production"}, nil); code != http.StatusForbidden {
		t.Fatalf("release manager creating a production env var: %d %s", code, b)
	}
	var v apiv1.EnvVar
	if code, b := alice.do("POST", "/projects/"+p.Id+"/env-vars", map[string]any{"key": "API_KEY", "value": "x",
		"kind": "runtime", "scope": "production"}, &v); code != http.StatusCreated {
		t.Fatalf("owner creating an env var: %d %s", code, b)
	}
	for _, c := range []struct{ method, path string }{{"PATCH", "/env-vars/" + v.Id}, {"DELETE", "/env-vars/" + v.Id}} {
		var body any
		if c.method == "PATCH" {
			body = map[string]any{"value": "y"}
		}
		if code, b := rm.do(c.method, c.path, body, nil); code != http.StatusForbidden {
			t.Fatalf("release manager %s env var: %d %s", c.method, code, b)
		}
	}
	if code, b := rm.do("POST", "/env-vars/"+v.Id+"/reveal", map[string]any{"reason": "I would like to see it"}, nil); code != http.StatusForbidden {
		t.Fatalf("release manager revealing a secret: %d %s", code, b)
	}
}

// Acceptance: removing a permission takes effect on the next request (no
// caching beyond the request), for a session and for a personal token.
func TestRemovingPermissionTakesEffectNextRequest(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	p := e.createProject(alice, team.Id, repo, inst)
	bob := e.signedIn("bob") // Developer: secrets:preview
	var tok struct {
		Secret string `json:"secret"`
	}
	if code, b := bob.do("POST", "/tokens", map[string]any{"name": "ci"}, &tok); code != http.StatusCreated {
		t.Fatalf("create token: %d %s", code, b)
	}
	bobToken := e.bearer(tok.Secret)
	// Developers may create projects (project:create). The guard checks
	// it before GitHub is asked, so with the permission a repo nobody can
	// read is repo_not_readable, without it forbidden.
	create := func(c *client) string {
		_, b := c.do("POST", "/teams/"+team.Id+"/projects", apiv1.ProjectCreate{Name: "x",
			Repo: apiv1.Repo{Owner: "acme", Name: "nope", InstallationId: inst.ID}}, nil)
		return errCode(b)
	}
	if create(bob) != "repo_not_readable" || create(bobToken) != "repo_not_readable" {
		t.Fatal("developer cannot create a project")
	}
	var roles apiv1.RoleList
	alice.do("GET", "/teams/"+team.Id+"/roles", nil, &roles)
	var dev apiv1.Role
	for _, r := range roles.Items {
		if *r.Template == "developer" {
			dev = r
		}
	}
	perms := slices.DeleteFunc(slices.Clone(dev.Permissions), func(p apiv1.PermissionName) bool { return p == "project:create" })
	if code, b := alice.do("PATCH", "/teams/"+team.Id+"/roles/"+dev.Id, apiv1.RoleUpdate{Permissions: &perms}, nil); code != http.StatusOK {
		t.Fatalf("edit developer role: %d %s", code, b)
	}
	if create(bob) != "forbidden" || create(bobToken) != "forbidden" {
		t.Fatal("a removed permission still works on the next request")
	}
	// Removing the member: their session and token lose the team at once.
	bu, _ := e.store.Users.GetByGithubLogin(e.ctx, "bob")
	if code, b := alice.do("DELETE", "/teams/"+team.Id+"/members/"+bu.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("remove member: %d %s", code, b)
	}
	for _, c := range []*client{bob, bobToken} {
		if code, _ := c.do("GET", "/projects/"+p.Id, nil, nil); code != http.StatusNotFound {
			t.Fatalf("removed member still reads the project: %d", code)
		}
	}
}

// Acceptance: nobody can grant a permission they don't hold, and the last
// member with roles:manage cannot be removed or downgraded.
func TestNoEscalationAndLastRoleManager(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice") // Owner of the default team
	team := defaultTeam(t, alice)
	au, _ := e.store.Users.GetByGithubLogin(e.ctx, "alice")
	carol := e.signedIn("carol")
	cu, _ := e.store.Users.GetByGithubLogin(e.ctx, "carol")
	// Carol may manage members and roles, but not deploy production.
	e.member(carol, team.Id, "Team lead", []string{"view", "members:manage", "roles:manage", "deploy:preview"})

	var roles apiv1.RoleList
	alice.do("GET", "/teams/"+team.Id+"/roles", nil, &roles)
	byTmpl := map[string]apiv1.Role{}
	for _, r := range roles.Items {
		byTmpl[string(*r.Template)] = r
	}
	owner, viewer := byTmpl["owner"], byTmpl["viewer"]

	// Creating a role with a permission she lacks.
	code, b := carol.do("POST", "/teams/"+team.Id+"/roles", apiv1.RoleCreate{Name: "Prod",
		Permissions: []apiv1.PermissionName{"view", "deploy:production"}}, nil)
	if code != http.StatusForbidden || errCode(b) != "forbidden" {
		t.Fatalf("creating a role with a permission one lacks: %d %s", code, b)
	}
	// Adding it to a role.
	vp := append(slices.Clone(viewer.Permissions), "deploy:production")
	if code, b := carol.do("PATCH", "/teams/"+team.Id+"/roles/"+viewer.Id, apiv1.RoleUpdate{Permissions: &vp}, nil); code != http.StatusForbidden {
		t.Fatalf("adding a permission one lacks to a role: %d %s", code, b)
	}
	// Assigning a role that holds it (to an existing member and a new one).
	if code, b := carol.do("PUT", "/teams/"+team.Id+"/members/"+cu.ID, map[string]any{"roleId": owner.Id}, nil); code != http.StatusForbidden {
		t.Fatalf("assigning oneself the Owner role: %d %s", code, b)
	}
	dave, _ := e.store.Users.Create(e.ctx, db.User{Name: "Dave"})
	if code, b := carol.do("PUT", "/teams/"+team.Id+"/members/"+dave.ID, map[string]any{"roleId": owner.Id}, nil); code != http.StatusForbidden {
		t.Fatalf("adding a member as Owner: %d %s", code, b)
	}
	// What she holds she may grant.
	if code, b := carol.do("PUT", "/teams/"+team.Id+"/members/"+dave.ID, map[string]any{"roleId": viewer.Id}, nil); code != http.StatusOK {
		t.Fatalf("adding a Viewer: %d %s", code, b)
	}
	// A members:manage holder without roles:manage cannot change a role.
	e.member(carol, team.Id, "Member admin", []string{"view", "members:manage"})
	if code, b := carol.do("PUT", "/teams/"+team.Id+"/members/"+dave.ID, map[string]any{"roleId": viewer.Id,
		"projectIds": []string{}}, nil); code != http.StatusForbidden {
		t.Fatalf("changing a member's role without roles:manage: %d %s", code, b)
	}
	// Alice is now the only member with roles:manage.
	if code, b := alice.do("DELETE", "/teams/"+team.Id+"/members/"+au.ID, nil, nil); code != http.StatusConflict || errCode(b) != "last_owner" {
		t.Fatalf("removing the last role manager: %d %s", code, b)
	}
	if code, b := alice.do("PUT", "/teams/"+team.Id+"/members/"+au.ID, map[string]any{"roleId": viewer.Id}, nil); code != http.StatusConflict || errCode(b) != "last_owner" {
		t.Fatalf("downgrading the last role manager: %d %s", code, b)
	}
	np := without(perms(owner.Permissions), "roles:manage")
	if code, b := alice.do("PATCH", "/teams/"+team.Id+"/roles/"+owner.Id, map[string]any{"permissions": np}, nil); code != http.StatusConflict || errCode(b) != "last_owner" {
		t.Fatalf("taking roles:manage off the last manager's role: %d %s", code, b)
	}
	// Limiting her to one project also leaves nobody managing the team.
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	p := e.createProject(alice, team.Id, repo, inst)
	if code, b := alice.do("PUT", "/teams/"+team.Id+"/members/"+au.ID, map[string]any{"roleId": owner.Id,
		"projectIds": []string{p.Id}}, nil); code != http.StatusConflict || errCode(b) != "last_owner" {
		t.Fatalf("limiting the last role manager to a project: %d %s", code, b)
	}
	// With a second manager, she can step down.
	if code, b := alice.do("PUT", "/teams/"+team.Id+"/members/"+dave.ID, map[string]any{"roleId": owner.Id}, nil); code != http.StatusOK {
		t.Fatalf("promoting Dave: %d %s", code, b)
	}
	if code, b := alice.do("DELETE", "/teams/"+team.Id+"/members/"+au.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("removing a manager when another remains: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action IN ('member.add','member.update','member.remove','role.create','role.update')`); n < 3 {
		t.Fatalf("%d membership/role audit entries", n)
	}
}

func perms(ps []apiv1.PermissionName) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = string(p)
	}
	return out
}

// Acceptance: a member limited to one project gets 403 on every other
// project in the team (404 when the role lacks view there).
func TestProjectLimitedMember(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	r1, r2 := e.gh.AddRepo("acme", "one"), e.gh.AddRepo("acme", "two")
	inst := e.gh.AddInstallation("acme", r1, r2)
	one := e.createProject(alice, team.Id, r1, inst)
	two := e.createProject(alice, team.Id, r2, inst)
	ctr := e.signedIn("contractor")
	cu, _ := e.store.Users.GetByGithubLogin(e.ctx, "contractor")
	var roles apiv1.RoleList
	alice.do("GET", "/teams/"+team.Id+"/roles", nil, &roles)
	var owner apiv1.Role
	for _, r := range roles.Items {
		if *r.Template == "owner" {
			owner = r
		}
	}
	if code, b := alice.do("PUT", "/teams/"+team.Id+"/members/"+cu.ID, map[string]any{"roleId": owner.Id,
		"projectIds": []string{one.Id}}, nil); code != http.StatusOK {
		t.Fatalf("limit contractor: %d %s", code, b)
	}
	if code, b := ctr.do("PATCH", "/projects/"+one.Id, apiv1.ProjectUpdate{Name: new("One")}, nil); code != http.StatusOK {
		t.Fatalf("contractor on their project: %d %s", code, b)
	}
	if code, b := ctr.do("PATCH", "/projects/"+two.Id, apiv1.ProjectUpdate{Name: new("Two")}, nil); code != http.StatusForbidden {
		t.Fatalf("contractor on another project: %d %s", code, b)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/projects/" + two.Id + "/builds", map[string]string{"branch": "main", "commitSha": fakegh.RandomSHA()}},
		{"POST", "/projects/" + two.Id + "/env-vars", map[string]any{"key": "K", "value": "v", "kind": "build", "scope": "production"}},
		{"DELETE", "/projects/" + two.Id, nil},
		// Team-level actions: a limited membership may only view.
		{"POST", "/teams/" + team.Id + "/roles", apiv1.RoleCreate{Name: "X", Permissions: []apiv1.PermissionName{"view"}}},
		{"PUT", "/teams/" + team.Id + "/members/" + cu.ID, map[string]any{"roleId": owner.Id}},
	} {
		if code, b := ctr.do(c.method, c.path, c.body, nil); code != http.StatusForbidden {
			t.Errorf("contractor %s %s: %d %s", c.method, c.path, code, b)
		}
	}
	// A limited role without view on the other project does not see it.
	e.member(ctr, team.Id, "Deployer", []string{"view", "deploy:preview"}, one.Id)
	if code, _ := ctr.do("GET", "/projects/"+one.Id, nil, nil); code != http.StatusOK {
		t.Fatalf("own project: %d", code)
	}
	var list apiv1.ProjectList
	ctr.do("GET", "/teams/"+team.Id+"/projects", nil, &list)
	if len(list.Items) != 1 || list.Items[0].Id != one.Id {
		t.Fatalf("contractor lists %+v", list.Items)
	}
}

// Teams: platform admins create and delete them (seeding the three roles
// and the outbox row the operator makes the namespace from); members:manage
// renames; custom roles are created, edited and deleted.
func TestTeamsAndRoles(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	root := e.rootToken()
	if code, b := alice.do("POST", "/teams", apiv1.TeamCreate{Slug: "mobile", Name: "Mobile"}, nil); code != http.StatusForbidden {
		t.Fatalf("non-admin creating a team: %d %s", code, b)
	}
	var team apiv1.Team
	if code, b := root.do("POST", "/teams", apiv1.TeamCreate{Slug: "mobile", Name: "Mobile"}, &team); code != http.StatusCreated ||
		*team.Namespace != "ployd-t-mobile" {
		t.Fatalf("create team: %d %s", code, b)
	}
	if code, b := root.do("POST", "/teams", apiv1.TeamCreate{Slug: "mobile", Name: "Again"}, nil); code != http.StatusConflict {
		t.Fatalf("duplicate slug: %d %s", code, b)
	}
	if code, b := root.do("POST", "/teams", apiv1.TeamCreate{Slug: "Bad_Slug", Name: "x"}, nil); code != http.StatusBadRequest {
		t.Fatalf("bad slug: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = 'team' AND object_id = $1
		AND payload = jsonb_build_object('id', $1::text, 'slug', 'mobile', 'deleted', false)`, team.Id); n != 1 {
		t.Fatalf("team outbox rows: %d", n)
	}
	var roles apiv1.RoleList
	root.do("GET", "/teams/"+team.Id+"/roles", nil, &roles)
	if len(roles.Items) != 3 {
		t.Fatalf("seeded roles: %+v", roles.Items)
	}
	var owner apiv1.Role
	for _, r := range roles.Items {
		if *r.Template == "owner" {
			owner = r
		}
	}
	au, _ := e.store.Users.GetByGithubLogin(e.ctx, "alice")
	if code, b := root.do("PUT", "/teams/"+team.Id+"/members/"+au.ID, map[string]any{"roleId": owner.Id}, nil); code != http.StatusOK {
		t.Fatalf("admin adds an owner: %d %s", code, b)
	}
	if code, b := alice.do("PATCH", "/teams/"+team.Id, apiv1.TeamUpdate{Name: new("Mobile apps")}, &team); code != http.StatusOK ||
		team.Name != "Mobile apps" {
		t.Fatalf("rename: %d %s", code, b)
	}
	var role apiv1.Role
	if code, b := alice.do("POST", "/teams/"+team.Id+"/roles", apiv1.RoleCreate{Name: "Ops",
		Permissions: []apiv1.PermissionName{"view", "jobs:run"}}, &role); code != http.StatusCreated || *role.Template != "custom" {
		t.Fatalf("create role: %d %s", code, b)
	}
	if code, b := alice.do("POST", "/teams/"+team.Id+"/roles", apiv1.RoleCreate{Name: "Bad",
		Permissions: []apiv1.PermissionName{"nope"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("unknown permission: %d %s", code, b)
	}
	if code, b := alice.do("PATCH", "/teams/"+team.Id+"/roles/"+role.Id, apiv1.RoleUpdate{Name: new("Operators")}, &role); code != http.StatusOK ||
		role.Name != "Operators" || len(role.Permissions) != 2 {
		t.Fatalf("rename role: %d %s", code, b)
	}
	bob, _ := e.store.Users.Create(e.ctx, db.User{Name: "Bob"})
	alice.do("PUT", "/teams/"+team.Id+"/members/"+bob.ID, map[string]any{"roleId": role.Id}, nil)
	if code, b := alice.do("DELETE", "/teams/"+team.Id+"/roles/"+role.Id, nil, nil); code != http.StatusConflict || errCode(b) != "role_in_use" {
		t.Fatalf("delete a held role: %d %s", code, b)
	}
	if code, b := alice.do("DELETE", "/teams/"+team.Id+"/roles/"+owner.Id, nil, nil); code != http.StatusConflict {
		t.Fatalf("delete a default role: %d %s", code, b)
	}
	alice.do("DELETE", "/teams/"+team.Id+"/members/"+bob.ID, nil, nil)
	if code, b := alice.do("DELETE", "/teams/"+team.Id+"/roles/"+role.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete role: %d %s", code, b)
	}
	// Deleting: refused while it has projects.
	repo := e.gh.AddRepo("acme", "app")
	inst := e.gh.AddInstallation("acme", repo)
	p := e.createProject(alice, team.Id, repo, inst)
	if code, b := root.do("DELETE", "/teams/"+team.Id, nil, nil); code != http.StatusConflict || errCode(b) != "team_not_empty" {
		t.Fatalf("delete a team with projects: %d %s", code, b)
	}
	alice.do("DELETE", "/projects/"+p.Id, nil, nil)
	if code, b := alice.do("DELETE", "/teams/"+team.Id, nil, nil); code != http.StatusForbidden {
		t.Fatalf("owner deleting a team: %d %s", code, b)
	}
	if code, b := root.do("DELETE", "/teams/"+team.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete team: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM outbox WHERE kind = 'team' AND object_id = $1
		AND payload = jsonb_build_object('id', $1::text, 'slug', 'mobile', 'deleted', true)`, team.Id); n != 1 {
		t.Fatalf("team delete outbox rows: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action IN ('team.create', 'team.delete')`); n != 2 {
		t.Fatalf("team audit entries: %d", n)
	}
}

// Personal API tokens: hashed at rest, shown once, act with the owner's
// roles, limited to the teams they name; created and revoked only from a
// session.
func TestPersonalTokens(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	alice := e.signedIn("alice")
	team := defaultTeam(t, alice)
	var tok struct {
		apiv1.ApiToken
		Secret string `json:"secret"`
	}
	if code, b := alice.do("POST", "/tokens", map[string]any{"name": "laptop", "teams": []string{team.Id},
		"expiresInDays": 30}, &tok); code != http.StatusCreated {
		t.Fatalf("create token: %d %s", code, b)
	}
	if !strings.HasPrefix(tok.Secret, "pld_") || !strings.HasPrefix(tok.Secret, *tok.Prefix) || tok.ExpiresAt == nil {
		t.Fatalf("token: %+v", tok)
	}
	if n := e.count(`SELECT count(*) FROM user_tokens WHERE hash = $1`, sha(tok.Secret)); n != 1 {
		t.Fatal("token not stored by hash")
	}
	if n := e.count(`SELECT count(*) FROM user_tokens WHERE position($1::bytea in hash) > 0`, []byte(tok.Secret)); n != 0 {
		t.Fatal("secret stored in clear")
	}
	bt := e.bearer(tok.Secret)
	var me apiv1.Me
	if code, b := bt.do("GET", "/me", nil, &me); code != http.StatusOK || me.User.Name != "alice" || len(me.Memberships) != 1 {
		t.Fatalf("token /me: %d %s", code, b)
	}
	var list struct {
		Items []apiv1.ApiToken `json:"items"`
	}
	alice.do("GET", "/tokens", nil, &list)
	if len(list.Items) != 1 || list.Items[0].Id != tok.Id {
		t.Fatalf("tokens: %+v", list.Items)
	}
	if code, b := bt.do("POST", "/tokens", map[string]any{"name": "wider"}, nil); code != http.StatusForbidden {
		t.Fatalf("a token minting a token: %d %s", code, b)
	}
	if code, b := alice.do("POST", "/tokens", map[string]any{"name": "x", "teams": []string{"team_00000000000000000000000000"}}, nil); code != http.StatusBadRequest {
		t.Fatalf("token for a foreign team: %d %s", code, b)
	}
	other := e.signedIn("other")
	if code, _ := other.do("DELETE", "/tokens/"+tok.Id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("revoking someone else's token: %d", code)
	}
	if code, b := alice.do("DELETE", "/tokens/"+tok.Id, nil, nil); code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", code, b)
	}
	if code, _ := bt.do("GET", "/me", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("revoked token: %d", code)
	}
}

// Break-glass (WP-18e): reading a secret value needs a reason, is audited,
// emits secret.revealed naming the team's role managers, and is refused to
// a member who may not change the variable.
func TestRevealEnvVar(t *testing.T) {
	e := newEnv(t)
	e.allowOrgs("acme")
	repo := e.gh.AddRepo("acme", "web")
	inst := e.gh.AddInstallation("acme", repo)
	alice := e.signedIn("alice") // Owner
	team := defaultTeam(t, alice)
	p := e.createProject(alice, team.Id, repo, inst)
	bob := e.signedIn("bob") // Developer: secrets:preview
	var prod, prev apiv1.EnvVar
	alice.do("POST", "/projects/"+p.Id+"/env-vars", map[string]any{"key": "DB", "value": "postgres://prod",
		"kind": "runtime", "scope": "production"}, &prod)
	// Preview-scoped variables are created by WP-12's API; seed one.
	pv, err := e.store.EnvVars.Create(e.ctx, db.EnvVar{ProjectID: p.Id, Key: "DB", Kind: "runtime", Scope: "preview",
		Value: "postgres://preview"})
	if err != nil {
		t.Fatal(err)
	}
	prev.Id = pv.ID
	if prod.Value != nil {
		t.Fatal("create returned a secret value")
	}
	if code, b := alice.do("POST", "/env-vars/"+prod.Id+"/reveal", map[string]any{"reason": "short"}, nil); code != http.StatusBadRequest {
		t.Fatalf("reveal without a real reason: %d %s", code, b)
	}
	if code, b := bob.do("POST", "/env-vars/"+prod.Id+"/reveal", map[string]any{"reason": "debugging the outage"}, nil); code != http.StatusForbidden {
		t.Fatalf("developer revealing a production secret: %d %s", code, b)
	}
	var got apiv1.EnvVar
	if code, b := bob.do("POST", "/env-vars/"+prev.Id+"/reveal", map[string]any{"reason": "debugging the preview"}, &got); code != http.StatusOK ||
		got.Value == nil || *got.Value != "postgres://preview" {
		t.Fatalf("developer revealing a preview secret: %d %s", code, b)
	}
	root := e.rootToken()
	if code, b := root.do("POST", "/env-vars/"+prod.Id+"/reveal", map[string]any{"reason": "support ticket 7 needs it"}, &got); code != http.StatusOK ||
		*got.Value != "postgres://prod" {
		t.Fatalf("platform admin reveal: %d %s", code, b)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'secret.reveal' AND details->>'reason' <> ''`); n != 2 {
		t.Fatalf("reveal audit entries: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE action = 'secret.reveal' AND actor_type = 'platform_admin'`); n != 1 {
		t.Fatalf("platform admin reveal not audited as such: %d", n)
	}
	evs, err := e.store.Events.ListAfter(e.ctx, team.Id, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	au, _ := e.store.Users.GetByGithubLogin(e.ctx, "alice")
	n := 0
	for _, ev := range evs {
		if ev.Type != "secret.revealed" {
			continue
		}
		n++
		notify, _ := ev.Data["notify"].([]any)
		if len(notify) != 1 || notify[0] != au.ID || ev.Data["reason"] == "" {
			t.Fatalf("event data: %+v", ev.Data)
		}
		validateEvent(t, map[string]any{"id": ev.ID, "type": ev.Type, "occurredAt": ev.OccurredAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
			"teamId": ev.TeamID, "projectId": *ev.ProjectID, "actor": ev.Actor, "data": ev.Data})
	}
	if n != 2 {
		t.Fatalf("%d secret.revealed events", n)
	}
	// The owners see it on their event feed.
	var listed struct {
		Items []apiv1.Event `json:"items"`
	}
	alice.do("GET", "/events?team="+team.Id+"&type=secret.revealed", nil, &listed)
	if len(listed.Items) != 2 {
		t.Fatalf("owner's events: %+v", listed.Items)
	}
}
