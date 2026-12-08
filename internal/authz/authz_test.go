// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package authz

import (
	"errors"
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

func TestCatalogue(t *testing.T) {
	want := map[Permission]bool{ // permission -> scoped
		ProjectRead: false, ProjectCreate: false, ProjectUpdate: false, ProjectDelete: false,
		BuildRead: false, BuildCancel: false, BuildApprove: false,
		Deploy: true, Rollback: true, Promote: false, ReleasePin: false,
		EnvRead: true, EnvWrite: true, SecretReveal: true,
		EnvironmentWake: true, EnvironmentShare: true,
		DomainManage: false, JobRead: false, JobManage: false, JobRun: false,
		MemberRead: false, MemberManage: false, RoleManage: false, TokenManage: false,
		EventRead: false,
	}
	cat := Catalogue()
	if len(cat) != len(want) {
		t.Fatalf("%d permissions, want %d", len(cat), len(want))
	}
	for _, i := range cat {
		scoped, ok := want[i.Permission]
		if !ok {
			t.Errorf("unexpected permission %s", i.Permission)
			continue
		}
		if i.Scoped != scoped || i.Permission.Scoped() != scoped {
			t.Errorf("%s: scoped=%v, want %v", i.Permission, i.Scoped, scoped)
		}
		if i.Description == "" {
			t.Errorf("%s: no description", i.Permission)
		}
	}
	if Permission("nope").Scoped() {
		t.Error("unknown permission is scoped")
	}
}

func TestTemplates(t *testing.T) {
	P, V := ScopeProduction, ScopePreview
	type c struct {
		p    Permission
		s    Scope
		want bool
	}
	cases := map[Template][]c{
		TemplateOwner: {
			{Deploy, P, true}, {Deploy, V, true}, {Rollback, P, true}, {Promote, "", true},
			{SecretReveal, P, true}, {EnvWrite, P, true}, {RoleManage, "", true},
			{MemberManage, "", true}, {TokenManage, "", true}, {ProjectDelete, "", true},
			{Deploy, "", true}, // all-scopes grant matches an unscoped query
		},
		TemplateDeveloper: {
			{ProjectRead, "", true}, {ProjectCreate, "", true}, {ProjectUpdate, "", true},
			{ProjectDelete, "", false},
			{BuildRead, "", true}, {BuildCancel, "", true}, {BuildApprove, "", true},
			{Deploy, V, true}, {Deploy, P, false}, {Deploy, "", false},
			{Rollback, V, true}, {Rollback, P, false},
			{Promote, "", false}, {ReleasePin, "", false},
			{EnvRead, P, true}, {EnvRead, V, true},
			{EnvWrite, V, true}, {EnvWrite, P, false},
			{SecretReveal, V, true}, {SecretReveal, P, false},
			{EnvironmentWake, V, true}, {EnvironmentWake, P, false},
			{EnvironmentShare, V, true}, {EnvironmentShare, P, false},
			{DomainManage, "", false},
			{JobRead, "", true}, {JobRun, "", true}, {JobManage, "", false},
			{MemberRead, "", true}, {MemberManage, "", false}, {RoleManage, "", false},
			{TokenManage, "", false}, {EventRead, "", true},
		},
		TemplateViewer: {
			{ProjectRead, "", true}, {BuildRead, "", true}, {EnvRead, P, true}, {EnvRead, V, true},
			{JobRead, "", true}, {MemberRead, "", true}, {EventRead, "", true},
			{SecretReveal, V, false}, {SecretReveal, P, false}, {Deploy, V, false},
			{ProjectCreate, "", false}, {BuildCancel, "", false}, {JobRun, "", false},
			{EnvWrite, V, false},
		},
	}
	for tpl, cs := range cases {
		r := mustTemplate(t, tpl)
		if err := ValidateRole(r); err != nil {
			t.Errorf("%s: %v", tpl, err)
		}
		for _, c := range cs {
			if got := Allow(r, c.p, c.s); got != c.want {
				t.Errorf("%s: Allow(%s, %q) = %v, want %v", tpl, c.p, c.s, got, c.want)
			}
		}
	}
	owner := mustTemplate(t, TemplateOwner)
	if len(owner.Grants) != len(Catalogue()) {
		t.Errorf("owner has %d grants, want every permission", len(owner.Grants))
	}
	if _, ok := TemplateRole("admin"); ok {
		t.Error("unknown template accepted")
	}
	if !CanAdminister(owner) || CanAdminister(mustTemplate(t, TemplateDeveloper)) {
		t.Error("CanAdminister")
	}
}

func TestAllowScopes(t *testing.T) {
	r := Role{Name: "x", Grants: []Grant{
		{Permission: Deploy, Scopes: []Scope{ScopeProduction}},
		{Permission: Promote, Scopes: []Scope{ScopePreview}}, // ignored: unscoped
		{Permission: EnvRead},
	}}
	cases := []struct {
		p    Permission
		s    Scope
		want bool
	}{
		{Deploy, ScopeProduction, true},
		{Deploy, ScopePreview, false},
		{Deploy, "branch:feat", false},
		{Promote, ScopeProduction, true},
		{EnvRead, "branch:feat", true},
		{Rollback, ScopeProduction, false},
	}
	for _, c := range cases {
		if got := Allow(r, c.p, c.s); got != c.want {
			t.Errorf("Allow(%s, %q) = %v, want %v", c.p, c.s, got, c.want)
		}
	}
	if got := AllowedScopes(r, Deploy); len(got) != 1 || got[0] != ScopeProduction {
		t.Errorf("AllowedScopes = %v", got)
	}
	if got := AllowedScopes(r, EnvRead); len(got) != 2 {
		t.Errorf("AllowedScopes = %v", got)
	}
}

func TestScopeOf(t *testing.T) {
	for in, want := range map[string]Scope{
		"production": ScopeProduction, "preview": ScopePreview, "branch:main": ScopePreview,
	} {
		if got := ScopeOfEnvVar(in); got != want {
			t.Errorf("ScopeOfEnvVar(%q) = %s", in, got)
		}
	}
	if ScopeOfEnvironmentKind("production") != ScopeProduction || ScopeOfEnvironmentKind("preview") != ScopePreview {
		t.Error("ScopeOfEnvironmentKind")
	}
}

func TestValidateRole(t *testing.T) {
	bad := map[string]Role{
		"no name":          {Name: " "},
		"unknown perm":     {Name: "x", Grants: []Grant{{Permission: "deploy.all"}}},
		"duplicate":        {Name: "x", Grants: []Grant{{Permission: Deploy}, {Permission: Deploy}}},
		"scope unscoped":   {Name: "x", Grants: []Grant{{Permission: Promote, Scopes: []Scope{ScopeProduction}}}},
		"unknown scope":    {Name: "x", Grants: []Grant{{Permission: Deploy, Scopes: []Scope{"staging"}}}},
		"scope twice":      {Name: "x", Grants: []Grant{{Permission: Deploy, Scopes: []Scope{ScopePreview, ScopePreview}}}},
		"unknown template": {Name: "x", Template: "admin"},
	}
	for name, r := range bad {
		if err := ValidateRole(r); !errors.Is(err, ErrInvalidRole) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := ValidateRoleCreate(Role{Name: "Release manager", Grants: []Grant{{Permission: Promote}}}); err != nil {
		t.Error(err)
	}
	if err := ValidateRoleCreate(Role{Name: "x", Template: TemplateOwner}); !errors.Is(err, ErrInvalidRole) {
		t.Errorf("custom role with template: %v", err)
	}
}

func without(r Role, p Permission) Role {
	out := r
	out.Grants = nil
	for _, g := range r.Grants {
		if g.Permission != p {
			out.Grants = append(out.Grants, g)
		}
	}
	return out
}

func TestValidateRoleEdit(t *testing.T) {
	owner := mustTemplate(t, TemplateOwner)
	dev := mustTemplate(t, TemplateDeveloper)

	// Owners may take deploy away from the owner role, and give developers
	// production deploy.
	if err := ValidateRoleEdit(owner, without(owner, Deploy)); err != nil {
		t.Error(err)
	}
	devProd := dev
	devProd.Grants = append(without(dev, Deploy).Grants, Grant{Permission: Deploy})
	if err := ValidateRoleEdit(dev, devProd); err != nil {
		t.Error(err)
	}
	// Developer may lose anything, even become empty.
	if err := ValidateRoleEdit(dev, Role{Name: "Developer", Template: TemplateDeveloper}); err != nil {
		t.Error(err)
	}

	for _, p := range LockoutPermissions {
		if err := ValidateRoleEdit(owner, without(owner, p)); !errors.Is(err, ErrOwnerRoleLocked) {
			t.Errorf("owner without %s: %v", p, err)
		}
	}
	renamed := owner
	renamed.Template = ""
	if err := ValidateRoleEdit(owner, renamed); !errors.Is(err, ErrInvalidRole) {
		t.Errorf("template dropped: %v", err)
	}
	bad := owner
	bad.Name = ""
	if err := ValidateRoleEdit(owner, bad); !errors.Is(err, ErrInvalidRole) {
		t.Errorf("invalid after: %v", err)
	}
}

func TestValidateRoleDelete(t *testing.T) {
	custom := Role{ID: "rol_x", Name: "Release manager"}
	cases := []struct {
		name    string
		r       Role
		holders int
		want    error
	}{
		{"owner", mustTemplate(t, TemplateOwner), 0, ErrOwnerRoleLocked},
		{"developer", mustTemplate(t, TemplateDeveloper), 0, ErrBuiltInRole},
		{"viewer", mustTemplate(t, TemplateViewer), 0, ErrBuiltInRole},
		{"custom in use", custom, 2, ErrRoleInUse},
		{"custom unused", custom, 0, nil},
	}
	for _, c := range cases {
		if err := ValidateRoleDelete(c.r, c.holders); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

func TestValidateMembers(t *testing.T) {
	owner := mustTemplate(t, TemplateOwner)
	dev := mustTemplate(t, TemplateDeveloper)
	admin := Role{Name: "Admin", Grants: []Grant{{Permission: RoleManage}, {Permission: MemberManage}}}
	half := Role{Name: "Half", Grants: []Grant{{Permission: RoleManage}}}
	roles := map[string]Role{"o": owner, "d": dev, "a": admin, "h": half}
	cases := []struct {
		members []string
		ok      bool
	}{
		{[]string{"o", "d"}, true},
		{[]string{"d", "a"}, true},
		{[]string{"d", "h"}, false},
		{[]string{"d", "missing"}, false},
		{nil, false},
	}
	for _, c := range cases {
		err := ValidateMembers(roles, c.members)
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrLastAdmin)) {
			t.Errorf("%v: %v", c.members, err)
		}
	}
}
