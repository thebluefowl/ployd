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
var specialPermissions = []string{"public", "authenticated", "platform-admin"}

// Every operation's x-ployd-permission is in the authz catalogue (or a
// special value), and x-ployd-scope is present exactly on scoped ones. This
// keeps openapi.yaml and internal/authz in sync.
func TestOpenAPIPermissions(t *testing.T) {
	doc := loadOpenAPI(t)
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			perm, _ := op.Extensions["x-ployd-permission"].(string)
			scope, hasScope := op.Extensions["x-ployd-scope"].(string)
			if slices.Contains(specialPermissions, perm) {
				if hasScope {
					t.Errorf("%s %s: x-ployd-scope on %s", method, path, perm)
				}
				if (perm == "public") != (op.Security != nil && len(*op.Security) == 0) {
					t.Errorf("%s %s: public must go with security: [] and only then", method, path)
				}
				continue
			}
			info, ok := authz.Lookup(authz.Permission(perm))
			if !ok {
				t.Errorf("%s %s: x-ployd-permission %q is not in internal/authz", method, path, perm)
				continue
			}
			switch {
			case info.Scoped && !hasScope:
				t.Errorf("%s %s: %s is scoped but has no x-ployd-scope", method, path, perm)
			case !info.Scoped && hasScope:
				t.Errorf("%s %s: %s is not scoped but has x-ployd-scope", method, path, perm)
			case hasScope && !slices.Contains([]string{"environment", "env-var", "production"}, scope):
				t.Errorf("%s %s: unknown x-ployd-scope %q", method, path, scope)
			}
		}
	}
}

// The PermissionName and PermissionScope enums are the authz catalogue and
// scopes, in order; the permission list example is the catalogue; the role
// example is the developer template.
func TestOpenAPIMatchesAuthz(t *testing.T) {
	doc := loadOpenAPI(t)
	var want []any
	for _, i := range authz.Catalogue() {
		want = append(want, string(i.Permission))
	}
	if got := doc.Components.Schemas["PermissionName"].Value.Enum; !reflect.DeepEqual(got, want) {
		t.Errorf("PermissionName enum %v, want %v", got, want)
	}
	var scopes []any
	for _, s := range authz.Scopes() {
		scopes = append(scopes, string(s))
	}
	if got := doc.Components.Schemas["PermissionScope"].Value.Enum; !reflect.DeepEqual(got, scopes) {
		t.Errorf("PermissionScope enum %v, want %v", got, scopes)
	}
	var tpls []any
	for _, tp := range authz.Templates() {
		tpls = append(tpls, string(tp))
	}
	if got := doc.Components.Schemas["RoleTemplate"].Value.Enum; !reflect.DeepEqual(got, tpls) {
		t.Errorf("RoleTemplate enum %v, want %v", got, tpls)
	}

	var list struct {
		Items []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Scoped      bool   `json:"scoped"`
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
		t.Fatalf("PermissionList.json has %d items, catalogue %d", len(list.Items), len(cat))
	}
	for i, it := range list.Items {
		if it.Name != string(cat[i].Permission) || it.Description != cat[i].Description || it.Scoped != cat[i].Scoped {
			t.Errorf("PermissionList.json item %d %+v differs from %+v", i, it, cat[i])
		}
	}

	var role struct {
		Template string `json:"template"`
		Grants   []struct {
			Permission string   `json:"permission"`
			Scopes     []string `json:"scopes"`
		} `json:"grants"`
	}
	b, err = os.ReadFile("examples/api/Role.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &role); err != nil {
		t.Fatal(err)
	}
	tpl, _ := authz.TemplateRole(authz.Template(role.Template))
	var got authz.Role
	got.Name = "x"
	for _, g := range role.Grants {
		gr := authz.Grant{Permission: authz.Permission(g.Permission)}
		for _, s := range g.Scopes {
			gr.Scopes = append(gr.Scopes, authz.Scope(s))
		}
		got.Grants = append(got.Grants, gr)
	}
	if !reflect.DeepEqual(got.Grants, tpl.Grants) {
		t.Errorf("Role.json grants differ from the %s template", role.Template)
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
