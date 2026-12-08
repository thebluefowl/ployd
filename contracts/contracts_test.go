// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package contracts_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"google.golang.org/protobuf/encoding/protojson"
	"sigs.k8s.io/yaml"

	"github.com/thebluefowl/ployd/contracts"
	"github.com/thebluefowl/ployd/internal/authz"
	edgev1 "github.com/thebluefowl/ployd/internal/edge/v1"
)

func compile(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	b, err := contracts.FS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if err := c.AddResource(name, doc); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	s, err := c.Compile(name)
	if err != nil {
		t.Fatalf("%s does not compile: %v", name, err)
	}
	return s
}

func readJSON(t *testing.T, path string) any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return v
}

func TestManifestExample(t *testing.T) {
	s := compile(t, contracts.ManifestSchema)
	if err := s.Validate(readJSON(t, "examples/manifest.json")); err != nil {
		t.Fatal(err)
	}
}

func TestManifestRejects(t *testing.T) {
	s := compile(t, contracts.ManifestSchema)
	bad := map[string]string{
		"uppercase hash":    `{"version":1,"releaseId":"rel_01jf3vc12b4c6d8e0f2g4h6j8k","files":{"/a":{"hash":"` + strings.Repeat("A", 64) + `","size":1,"contentType":"x"}},"routes":[],"headers":[],"redirects":[],"fallback":null}`,
		"relative path":     `{"version":1,"releaseId":"rel_01jf3vc12b4c6d8e0f2g4h6j8k","files":{"a.js":{"hash":"` + strings.Repeat("a", 64) + `","size":1,"contentType":"x"}},"routes":[],"headers":[],"redirects":[],"fallback":null}`,
		"unknown version":   `{"version":2,"releaseId":"rel_01jf3vc12b4c6d8e0f2g4h6j8k","files":{},"routes":[],"headers":[],"redirects":[],"fallback":null}`,
		"bad redirect code": `{"version":1,"releaseId":"rel_01jf3vc12b4c6d8e0f2g4h6j8k","files":{},"routes":[],"headers":[],"redirects":[{"source":"/a","destination":"/b","status":200}],"fallback":null}`,
	}
	for name, doc := range bad {
		v, _ := jsonschema.UnmarshalJSON(strings.NewReader(doc))
		if s.Validate(v) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRoutesExample(t *testing.T) {
	s := compile(t, contracts.RoutesSchema)
	if err := s.Validate(readJSON(t, "examples/routes-current.json")); err != nil {
		t.Fatal(err)
	}
	// The schema must agree with edge.proto: the example parses strictly
	// into the generated RouteSnapshot.
	b, err := os.ReadFile("examples/routes-current.json")
	if err != nil {
		t.Fatal(err)
	}
	var snap edgev1.RouteSnapshot
	if err := protojson.Unmarshal(b, &snap); err != nil {
		t.Fatalf("routes-current.json is not a RouteSnapshot: %v", err)
	}
	if snap.GetRevision() != 4812 || len(snap.GetRoutes()) != 2 {
		t.Errorf("revision %d, %d routes", snap.GetRevision(), len(snap.GetRoutes()))
	}
	if snap.GetRoutes()[1].GetServer().GetState() != edgev1.ServerState_SERVER_STATE_SLEEPING {
		t.Errorf("server state %v", snap.GetRoutes()[1].GetServer().GetState())
	}
}

func TestEventExamples(t *testing.T) {
	s := compile(t, contracts.EventsSchema)
	var schema struct {
		Properties struct {
			Type struct {
				Enum []string `json:"enum"`
			} `json:"type"`
		} `json:"properties"`
	}
	b, _ := contracts.FS.ReadFile(contracts.EventsSchema)
	if err := json.Unmarshal(b, &schema); err != nil {
		t.Fatal(err)
	}
	// Every event type has an example, and every example validates.
	for _, typ := range schema.Properties.Type.Enum {
		path := filepath.Join("examples", "events", typ+".json")
		if _, err := os.Stat(path); err != nil {
			t.Errorf("no example for %s", typ)
			continue
		}
		if err := s.Validate(readJSON(t, path)); err != nil {
			t.Errorf("%s: %v", typ, err)
		}
	}
	files, _ := filepath.Glob("examples/events/*.json")
	if len(files) != len(schema.Properties.Type.Enum) {
		t.Errorf("%d examples for %d event types", len(files), len(schema.Properties.Type.Enum))
	}
}

func TestEventDataIsCheckedPerType(t *testing.T) {
	s := compile(t, contracts.EventsSchema)
	ev := readJSON(t, "examples/events/deploy.succeeded.json").(map[string]any)
	delete(ev["data"].(map[string]any), "releaseId")
	if s.Validate(ev) == nil {
		t.Error("deploy.succeeded without releaseId accepted")
	}
	ev = readJSON(t, "examples/events/build.started.json").(map[string]any)
	ev["type"] = "build.exploded"
	if s.Validate(ev) == nil {
		t.Error("unknown event type accepted")
	}
}

func validateTOML(t *testing.T, s *jsonschema.Schema, src string) error {
	t.Helper()
	var v map[string]any
	if _, err := toml.Decode(src, &v); err != nil {
		t.Fatalf("toml: %v", err)
	}
	// Round-trip through JSON so numbers and maps have the types the
	// validator expects.
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return s.Validate(doc)
}

func TestPloydTomlExamples(t *testing.T) {
	s := compile(t, contracts.PloydSchema)
	files, _ := filepath.Glob("examples/*.toml")
	if len(files) == 0 {
		t.Fatal("no ployd.toml examples")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateTOML(t, s, string(b)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestPloydTomlRejects(t *testing.T) {
	s := compile(t, contracts.PloydSchema)
	bad := map[string]string{
		"typo in key":        "[build]\ncomand = \"x\"\n",
		"job with both":      "[[jobs]]\nname = \"a\"\npath = \"/x\"\ncommand = \"y\"\n",
		"job with neither":   "[[jobs]]\nname = \"a\"\n",
		"bad duration":       "[server]\nroute_timeout = \"60\"\n",
		"node not a major":   "[build]\nnode = \"24.1.0\"\n",
		"cron with 4 fields": "[[jobs]]\nname = \"a\"\npath = \"/x\"\nschedule = \"* * * *\"\n",
	}
	for name, src := range bad {
		if validateTOML(t, s, src) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func loadOpenAPI(t *testing.T) *openapi3.T {
	t.Helper()
	b, err := contracts.FS.ReadFile(contracts.OpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := openapi3.NewLoader().LoadFromData(b)
	if err != nil {
		t.Fatalf("openapi.yaml does not load: %v", err)
	}
	if err := doc.Validate(context.Background(), openapi3.EnableExamplesValidation()); err != nil {
		t.Fatalf("openapi.yaml is not valid: %v", err)
	}
	return doc
}

func TestOpenAPIValid(t *testing.T) {
	doc := loadOpenAPI(t)
	// Every operation says its phase and permission (see README).
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			for _, ext := range []string{"x-ployd-phase", "x-ployd-permission"} {
				if _, ok := op.Extensions[ext]; !ok {
					t.Errorf("%s %s: missing %s", method, path, ext)
				}
			}
			for _, ext := range []string{"x-ployd-role", "x-ployd-role-note", "x-ployd-unconfirmed"} {
				if _, ok := op.Extensions[ext]; ok {
					t.Errorf("%s %s: %s is retired", method, path, ext)
				}
			}
			if op.OperationID == "" {
				t.Errorf("%s %s: missing operationId", method, path)
			}
		}
	}
}

// specialPermissions are the x-ployd-permission values that are not team
// permissions.
var specialPermissions = []string{"public", "authenticated", "platform-admin", "break-glass"}

// permissionsDoc is contracts/permissions.yaml as JSON.
func permissionsDoc(t *testing.T) any {
	t.Helper()
	b, err := contracts.FS.ReadFile(contracts.Permissions)
	if err != nil {
		t.Fatal(err)
	}
	j, err := yaml.YAMLToJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(string(j)))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// permissions.yaml validates against its schema, and authz loads it (which
// checks what the schema cannot: families have both halves, templates name
// known permissions).
func TestPermissionsFile(t *testing.T) {
	s := compile(t, contracts.PermissionsSchema)
	doc := permissionsDoc(t)
	if err := s.Validate(doc); err != nil {
		t.Fatal(err)
	}
	if len(authz.Catalogue()) != len(doc.(map[string]any)["permissions"].([]any)) {
		t.Error("authz does not load every permission")
	}
	bad := doc.(map[string]any)
	bad["permissions"] = append(bad["permissions"].([]any), map[string]any{"name": "x", "description": "x", "environment": "staging"})
	if s.Validate(bad) == nil {
		t.Error("unknown environment accepted")
	}
}

// checkOpPermission checks an operation's x-ployd-permission: a special value,
// a permission of permissions.yaml, or "<family>:{env}" with x-ployd-scope.
func checkOpPermission(perm, scope string, hasScope bool) string {
	if slices.Contains(specialPermissions, perm) {
		if hasScope {
			return "x-ployd-scope on " + perm
		}
		return ""
	}
	if fam, ok := strings.CutSuffix(perm, ":{env}"); ok {
		if !slices.Contains(authz.Families(), fam) {
			return perm + ": " + fam + " is not a family split by environment"
		}
		if !hasScope || !slices.Contains([]string{"environment", "env-var"}, scope) {
			return perm + " needs x-ployd-scope environment or env-var"
		}
		return ""
	}
	if _, ok := authz.Lookup(authz.Permission(perm)); !ok {
		return "x-ployd-permission " + perm + " is not in contracts/permissions.yaml"
	}
	if hasScope {
		return perm + " is a single permission but has x-ployd-scope"
	}
	return ""
}

// Every operation's x-ployd-permission names a permission of
// permissions.yaml, a family with its scope, or a special value. This keeps
// openapi.yaml and permissions.yaml in sync.
func TestOpenAPIPermissions(t *testing.T) {
	doc := loadOpenAPI(t)
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			perm, _ := op.Extensions["x-ployd-permission"].(string)
			scope, hasScope := op.Extensions["x-ployd-scope"].(string)
			if msg := checkOpPermission(perm, scope, hasScope); msg != "" {
				t.Errorf("%s %s: %s", method, path, msg)
			}
			if (perm == "public") != (op.Security != nil && len(*op.Security) == 0) {
				t.Errorf("%s %s: public must go with security: [] and only then", method, path)
			}
		}
	}
	for _, c := range []struct{ perm, scope string }{
		{"deploy", "environment"}, {"view:{env}", "environment"}, {"deploy:{env}", ""},
		{"deploy:{env}", "production"}, {"deploy:production", "environment"}, {"secret.reveal", ""},
		{"secrets:reveal", ""}, {"public", "environment"},
	} {
		if checkOpPermission(c.perm, c.scope, c.scope != "") == "" {
			t.Errorf("%q with scope %q accepted", c.perm, c.scope)
		}
	}
}

// The deploy-related operations check the spec's permissions (main tab,
// Roles and permissions; WP-03), and reading a secret is break-glass.
func TestOpenAPIDeployPermissions(t *testing.T) {
	doc := loadOpenAPI(t)
	want := map[string][2]string{ // operationId -> permission, scope
		"createBuild":           {"deploy:{env}", "environment"},
		"cancelBuild":           {"deploy:{env}", "environment"},
		"approveBuild":          {"deploy:preview", ""},
		"setAutoDeploy":         {"deploy:production", ""},
		"createShareLink":       {"deploy:{env}", "environment"},
		"rollback":              {"rollback:{env}", "environment"},
		"promoteRelease":        {"promote", ""},
		"createEnvVar":          {"secrets:{env}", "env-var"},
		"importEnvVars":         {"secrets:{env}", "env-var"},
		"updateEnvVar":          {"secrets:{env}", "env-var"},
		"deleteEnvVar":          {"secrets:{env}", "env-var"},
		"getEnvVar":             {"view", ""},
		"revealEnvVar":          {"break-glass", ""},
		"createProject":         {"project:create", ""},
		"deleteProject":         {"project:admin", ""},
		"runJob":                {"jobs:run", ""},
		"updateJob":             {"jobs:edit", ""},
		"setMember":             {"members:manage", ""},
		"updateRole":            {"roles:manage", ""},
		"listPermissions":       {"authenticated", ""},
		"updateInstallSettings": {"platform-admin", ""},
	}
	got := map[string][2]string{}
	phase := map[string]any{}
	for _, item := range doc.Paths.Map() {
		for _, op := range item.Operations() {
			perm, _ := op.Extensions["x-ployd-permission"].(string)
			scope, _ := op.Extensions["x-ployd-scope"].(string)
			got[op.OperationID] = [2]string{perm, scope}
			phase[op.OperationID] = op.Extensions["x-ployd-phase"]
		}
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %v, want %v", id, got[id], w)
		}
	}
	// Role editing and custom roles are WP-18 (Phase 2); so is break-glass.
	for _, id := range []string{"createRole", "updateRole", "deleteRole", "revealEnvVar"} {
		if n, _ := phase[id].(float64); n != 2 {
			t.Errorf("%s: x-ployd-phase %v, want 2", id, phase[id])
		}
	}
	if p := doc.Paths.Find("/env-vars/{envVar}/reveal").Post; p.RequestBody == nil ||
		!slices.Contains(p.RequestBody.Value.Content.Get("application/json").Schema.Value.Required, "reason") {
		t.Error("break-glass reveal must require a reason")
	}
	if len(doc.Paths.Find("/env-vars/{envVar}").Get.Parameters) != 0 {
		t.Error("getEnvVar must not take reveal")
	}
}

// The PermissionName and RoleTemplate enums, the permission list example
// and the role example (the developer template) follow permissions.yaml.
func TestOpenAPIMatchesAuthz(t *testing.T) {
	doc := loadOpenAPI(t)
	var want []any
	for _, i := range authz.Catalogue() {
		want = append(want, string(i.Permission))
	}
	if got := doc.Components.Schemas["PermissionName"].Value.Enum; !reflect.DeepEqual(got, want) {
		t.Errorf("PermissionName enum %v, want %v", got, want)
	}
	var tpls []any
	for _, tp := range authz.Templates() {
		tpls = append(tpls, string(tp))
	}
	tpls = append(tpls, string(authz.TemplateCustom))
	if got := doc.Components.Schemas["RoleTemplate"].Value.Enum; !reflect.DeepEqual(got, tpls) {
		t.Errorf("RoleTemplate enum %v, want %v", got, tpls)
	}
	for _, gone := range []string{"Grant", "PermissionScope"} {
		if doc.Components.Schemas[gone] != nil {
			t.Errorf("schema %s is retired", gone)
		}
	}

	var list struct {
		Items []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Environment string `json:"environment"`
		} `json:"items"`
	}
	b, err := os.ReadFile("examples/api/PermissionList.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	cat := authz.Catalogue()
	if len(list.Items) != len(cat) {
		t.Fatalf("PermissionList.json has %d items, permissions.yaml %d", len(list.Items), len(cat))
	}
	for i, it := range list.Items {
		if it.Name != string(cat[i].Permission) || it.Description != cat[i].Description || it.Environment != string(cat[i].Environment) {
			t.Errorf("PermissionList.json item %d %+v differs from %+v", i, it, cat[i])
		}
	}

	var role struct {
		Template    string             `json:"template"`
		Permissions []authz.Permission `json:"permissions"`
	}
	b, err = os.ReadFile("examples/api/Role.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &role); err != nil {
		t.Fatal(err)
	}
	tpl, ok := authz.TemplateRole(authz.Template(role.Template))
	if !ok || !slices.Equal(role.Permissions, tpl.Permissions) {
		t.Errorf("Role.json permissions differ from the %s template", role.Template)
	}
}

// Each file in examples/api is named after a component schema and must
// validate against it.
func TestOpenAPIExamples(t *testing.T) {
	doc := loadOpenAPI(t)
	files, _ := filepath.Glob("examples/api/*.json")
	if len(files) == 0 {
		t.Fatal("no API examples")
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		ref := doc.Components.Schemas[name]
		if ref == nil {
			t.Errorf("%s: no schema %s", f, name)
			continue
		}
		b, _ := os.ReadFile(f)
		var v any
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		if err := ref.Value.VisitJSON(v, openapi3.MultiErrors()); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
