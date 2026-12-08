// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package authz

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func mustTemplate(t *testing.T, tpl Template) Role {
	t.Helper()
	r, ok := TemplateRole(tpl)
	if !ok {
		t.Fatalf("no template %s", tpl)
	}
	return r
}

// The spec's permission table, exactly (main tab, Roles and permissions).
func TestCatalogue(t *testing.T) {
	want := []struct {
		p   Permission
		env Environment
	}{
		{View, EnvNone},
		{DeployPreview, EnvPreview}, {DeployProduction, EnvProduction},
		{RollbackPreview, EnvPreview}, {RollbackProduction, EnvProduction},
		{Promote, EnvNone},
		{SecretsPreview, EnvPreview}, {SecretsProduction, EnvProduction},
		{JobsRun, EnvNone}, {JobsEdit, EnvNone}, {WorkflowsEdit, EnvNone},
		{ProjectCreate, EnvNone}, {ProjectAdmin, EnvNone},
		{MembersManage, EnvNone}, {RolesManage, EnvNone},
	}
	cat := Catalogue()
	if len(cat) != len(want) {
		t.Fatalf("%d permissions, want %d", len(cat), len(want))
	}
	for i, w := range want {
		if cat[i].Permission != w.p || cat[i].Environment != w.env || cat[i].Description == "" {
			t.Errorf("permission %d = %+v, want %s (%s)", i, cat[i], w.p, w.env)
		}
	}
	if got := Families(); !slices.Equal(got, []string{"deploy", "rollback", "secrets"}) {
		t.Errorf("Families = %v", got)
	}
	if _, ok := Lookup("deploy"); ok {
		t.Error("a family name is not a permission")
	}
}

func TestTemplates(t *testing.T) {
	all := func() []Permission {
		var ps []Permission
		for _, i := range Catalogue() {
			ps = append(ps, i.Permission)
		}
		return ps
	}()
	want := map[Template][]Permission{
		TemplateOwner: all,
		TemplateDeveloper: {View, DeployPreview, RollbackPreview, SecretsPreview, JobsRun, JobsEdit,
			WorkflowsEdit, ProjectCreate},
		TemplateViewer: {View},
	}
	names := map[Template]string{TemplateOwner: "Owner", TemplateDeveloper: "Developer", TemplateViewer: "Viewer"}
	if !slices.Equal(Templates(), []Template{TemplateOwner, TemplateDeveloper, TemplateViewer}) {
		t.Errorf("Templates = %v", Templates())
	}
	for tpl, ps := range want {
		r := mustTemplate(t, tpl)
		if !slices.Equal(r.Permissions, ps) || r.Name != names[tpl] || r.Template != tpl {
			t.Errorf("%s = %+v, want %v", tpl, r, ps)
		}
		if err := ValidateRole(r); err != nil {
			t.Errorf("%s: %v", tpl, err)
		}
	}
	if _, ok := TemplateRole(TemplateCustom); ok {
		t.Error("custom is not a default template")
	}
	// A copy: editing it does not change the template.
	r := mustTemplate(t, TemplateViewer)
	r.Permissions[0] = RolesManage
	if mustTemplate(t, TemplateViewer).Permissions[0] != View {
		t.Error("TemplateRole shares its slice")
	}
}

func TestForEnvironment(t *testing.T) {
	cases := []struct {
		a    Action
		kind string
		want Permission
	}{
		{ActionDeploy, "production", DeployProduction},
		{ActionDeploy, "preview", DeployPreview},
		{ActionRollback, "production", RollbackProduction},
		{ActionRollback, "preview", RollbackPreview},
		{ActionSecrets, "production", SecretsProduction},
		{ActionSecrets, "preview", SecretsPreview},
		{ActionSecrets, "branch:feat/x", SecretsPreview}, // a preview permission covers branch vars
	}
	for _, c := range cases {
		got, err := ForEnvironment(c.a, c.kind)
		if err != nil || got != c.want {
			t.Errorf("ForEnvironment(%s, %s) = %s, %v; want %s", c.a, c.kind, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "Production", "staging", "branch:"} {
		if _, err := ForEnvironment(ActionDeploy, bad); !errors.Is(err, ErrUnknownEnvironment) {
			t.Errorf("ForEnvironment(deploy, %q) err = %v", bad, err)
		}
	}
	if _, err := ForEnvironment("promote", "production"); err == nil {
		t.Error("promote is not split by environment")
	}
}

func TestAllow(t *testing.T) {
	dev := mustTemplate(t, TemplateDeveloper).Permissions
	owner := mustTemplate(t, TemplateOwner).Permissions
	cases := []struct {
		name     string
		perms    []Permission
		projects []string
		p        Permission
		project  string
		want     bool
	}{
		{"developer deploys a preview", dev, nil, DeployPreview, "prj_a", true},
		{"developer cannot deploy production", dev, nil, DeployProduction, "prj_a", false},
		{"developer cannot promote", dev, nil, Promote, "prj_a", false},
		{"developer cannot write production vars", dev, nil, SecretsProduction, "prj_a", false},
		{"developer creates projects", dev, nil, ProjectCreate, "", true},
		{"developer cannot admin a project", dev, nil, ProjectAdmin, "prj_a", false},
		{"owner manages roles", owner, nil, RolesManage, "", true},
		{"unknown permission", []Permission{"deploy"}, nil, "deploy", "prj_a", false},
		{"limited to a project: that project", owner, []string{"prj_a"}, DeployProduction, "prj_a", true},
		{"limited to a project: another", owner, []string{"prj_a"}, DeployProduction, "prj_b", false},
		{"limited: team view", owner, []string{"prj_a"}, View, "", true},
		{"limited: no team-level manage", owner, []string{"prj_a"}, MembersManage, "", false},
		{"limited: no project create", owner, []string{"prj_a"}, ProjectCreate, "", false},
	}
	for _, c := range cases {
		if got := Allow(c.perms, c.projects, c.p, c.project); got != c.want {
			t.Errorf("%s: Allow = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCanGrant(t *testing.T) {
	dev := mustTemplate(t, TemplateDeveloper).Permissions
	owner := mustTemplate(t, TemplateOwner).Permissions
	if err := CanGrant(owner, dev); err != nil {
		t.Errorf("owner grants developer: %v", err)
	}
	if err := CanGrant(dev, []Permission{View, DeployPreview}); err != nil {
		t.Errorf("subset: %v", err)
	}
	err := CanGrant(dev, []Permission{DeployProduction, View, RolesManage, DeployProduction})
	if !errors.Is(err, ErrEscalation) || !strings.Contains(err.Error(), "deploy:production, roles:manage") {
		t.Errorf("escalation err = %v", err)
	}
	if CanGrant(nil, nil) != nil {
		t.Error("granting nothing is fine")
	}
}

func roles(t *testing.T) map[string]Role {
	o, d, v := mustTemplate(t, TemplateOwner), mustTemplate(t, TemplateDeveloper), mustTemplate(t, TemplateViewer)
	o.ID, d.ID, v.ID = "rol_owner", "rol_dev", "rol_viewer"
	return map[string]Role{o.ID: o, d.ID: d, v.ID: v}
}

func TestValidateMembers(t *testing.T) {
	rs := roles(t)
	if err := ValidateMembers(rs, []Membership{{RoleID: "rol_dev"}, {RoleID: "rol_owner"}}); err != nil {
		t.Error(err)
	}
	for name, ms := range map[string][]Membership{
		"last one removed":     {{RoleID: "rol_dev"}, {RoleID: "rol_viewer"}},
		"no members":           nil,
		"owner limited to one": {{RoleID: "rol_owner", ProjectIDs: []string{"prj_a"}}},
		"unknown role":         {{RoleID: "rol_gone"}},
	} {
		if err := ValidateMembers(rs, ms); !errors.Is(err, ErrLastRoleManager) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidateRole(t *testing.T) {
	ok := Role{Name: "Release manager", Template: TemplateCustom,
		Permissions: []Permission{View, DeployProduction, RollbackProduction}}
	if err := ValidateRole(ok); err != nil {
		t.Fatal(err)
	}
	bad := map[string]Role{
		"no name":          {Template: TemplateCustom},
		"long name":        {Name: strings.Repeat("x", 101), Template: TemplateCustom},
		"no template":      {Name: "x"},
		"unknown template": {Name: "x", Template: "admin"},
		"unknown perm":     {Name: "x", Template: TemplateCustom, Permissions: []Permission{"deploy"}},
		"twice":            {Name: "x", Template: TemplateCustom, Permissions: []Permission{View, View}},
		"reveal is no permission": {Name: "x", Template: TemplateCustom,
			Permissions: []Permission{"secrets:reveal"}},
	}
	for name, r := range bad {
		if err := ValidateRole(r); !errors.Is(err, ErrInvalidRole) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidateRoleCreate(t *testing.T) {
	dev := mustTemplate(t, TemplateDeveloper).Permissions
	owner := mustTemplate(t, TemplateOwner).Permissions
	rm := Role{Name: "Release manager", Template: TemplateCustom,
		Permissions: []Permission{View, DeployProduction, RollbackProduction}}
	if err := ValidateRoleCreate(owner, rm); err != nil {
		t.Error(err)
	}
	if err := ValidateRoleCreate(dev, rm); !errors.Is(err, ErrEscalation) {
		t.Errorf("developer creating a production role: %v", err)
	}
	rm.Template = TemplateOwner
	if err := ValidateRoleCreate(owner, rm); !errors.Is(err, ErrInvalidRole) {
		t.Errorf("new role claiming a template: %v", err)
	}
}

func TestValidateRoleEdit(t *testing.T) {
	rs := roles(t)
	owner := rs["rol_owner"].Permissions
	members := []Membership{{RoleID: "rol_owner"}, {RoleID: "rol_dev"}}

	// An owner adds production deploy to Developer.
	dev := rs["rol_dev"]
	after := dev
	after.Permissions = append(slices.Clone(dev.Permissions), DeployProduction)
	if err := ValidateRoleEdit(owner, dev, after, rs, members); err != nil {
		t.Errorf("owner edits developer: %v", err)
	}
	// Someone holding only roles:manage and view cannot add what they lack,
	// but can remove it.
	limited := []Permission{View, RolesManage}
	if err := ValidateRoleEdit(limited, dev, after, rs, members); !errors.Is(err, ErrEscalation) {
		t.Errorf("escalation: %v", err)
	}
	removed := dev
	removed.Permissions = []Permission{View}
	if err := ValidateRoleEdit(limited, dev, removed, rs, members); err != nil {
		t.Errorf("removing: %v", err)
	}
	// The default templates can be edited, owner included, as long as
	// someone keeps roles:manage.
	o := rs["rol_owner"]
	noManage := o
	noManage.Permissions = slices.DeleteFunc(slices.Clone(o.Permissions), func(p Permission) bool { return p == RolesManage })
	if err := ValidateRoleEdit(owner, o, noManage, rs, members); !errors.Is(err, ErrLastRoleManager) {
		t.Errorf("last roles:manage: %v", err)
	}
	rs2 := roles(t)
	custom := Role{ID: "rol_admin", Name: "Admins", Template: TemplateCustom, Permissions: []Permission{View, RolesManage}}
	rs2[custom.ID] = custom
	if err := ValidateRoleEdit(owner, o, noManage, rs2, append(members, Membership{RoleID: custom.ID})); err != nil {
		t.Errorf("another member keeps roles:manage: %v", err)
	}
	renamed := o
	renamed.Template = TemplateCustom
	if err := ValidateRoleEdit(owner, o, renamed, rs, members); !errors.Is(err, ErrInvalidRole) {
		t.Errorf("template change: %v", err)
	}
}

func TestValidateRoleDelete(t *testing.T) {
	if err := ValidateRoleDelete(0); err != nil {
		t.Error(err)
	}
	if err := ValidateRoleDelete(2); !errors.Is(err, ErrRoleInUse) {
		t.Error(err)
	}
}

func TestParseRejects(t *testing.T) {
	head := "version: 1\ntemplates:\n  - {name: owner, displayName: O, permissions: []}\n  - {name: developer, displayName: D, permissions: []}\n  - {name: viewer, displayName: V, permissions: []}\npermissions:\n"
	bad := map[string]string{
		"half a family":   head + "  - {name: deploy:preview, description: x, environment: preview}\n",
		"bad env name":    head + "  - {name: deploy, description: x, environment: preview}\n",
		"repeated":        head + "  - {name: view, description: x, environment: none}\n  - {name: view, description: x, environment: none}\n",
		"unknown env":     head + "  - {name: view, description: x, environment: staging}\n",
		"unknown field":   head + "  - {name: view, description: x, environment: none, scoped: true}\n",
		"template perm":   "version: 1\npermissions: []\ntemplates:\n  - {name: owner, displayName: O, permissions: [view]}\n",
		"missing tpl":     "version: 1\npermissions: []\ntemplates: []\n",
		"unknown version": "version: 2\npermissions: []\ntemplates: []\n",
	}
	for name, doc := range bad {
		if _, err := parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parse([]byte(head + "  - {name: view, description: x, environment: none}\n")); err != nil {
		t.Errorf("minimal file: %v", err)
	}
}
