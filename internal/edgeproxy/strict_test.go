// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"strings"
	"testing"
)

// The strictness of serde: what Rust refuses, Go refuses.
func TestManifestStrictness(t *testing.T) {
	const base = `{"version":1,"releaseId":"r","files":{}`
	for name, doc := range map[string]string{
		"null files":            base[:len(base)-len(`"files":{}`)] + `"files":null}`,
		"missing releaseId":     `{"version":1,"files":{}}`,
		"version as string":     `{"version":"1","releaseId":"r","files":{}}`,
		"negative version":      `{"version":-1,"releaseId":"r","files":{}}`,
		"file without hash":     base[:len(base)-2] + `{"/a":{"size":1,"contentType":"x"}}}`,
		"file size as string":   base[:len(base)-2] + `{"/a":{"hash":"h","size":"1","contentType":"x"}}}`,
		"null routes list":      base + `,"routes":null}`,
		"redirect no status":    base + `,"redirects":[{"source":"/a","destination":"/b"}]}`,
		"redirect status 70000": base + `,"redirects":[{"source":"/a","destination":"/b","status":70000}]}`,
		"top level array":       `[]`,
		"trailing garbage":      base + `} x`,
	} {
		if _, err := ParseManifest([]byte(doc)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for name, doc := range map[string]string{
		"unknown fields ignored": base + `,"somethingNew":{"a":1}}`,
		"null fallback":          base + `,"fallback":null}`,
		"empty releaseId":        `{"version":1,"releaseId":"","files":{}}`,
		"null publicEnv":         base + `,"publicEnv":null}`,
	} {
		if _, err := ParseManifest([]byte(doc)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRoutesJSONStrictness(t *testing.T) {
	good := `{"revision":"12","generatedAt":"2026-12-08T10:00:00Z","routes":[{"hostname":"a.test","teamId":"t","projectId":"p","environmentId":"e","kind":"ENVIRONMENT_KIND_PRODUCTION","releaseId":"r","spa":{"manifestKey":"manifests/r.json"}}]}`
	snap, err := ParseRoutesJSON([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	mustEq(t, "revision", snap.Revision, 12)
	mustEq(t, "routes", len(snap.Routes), 1)
	// Revision as a number, kind as its number, are fine too.
	if _, err := ParseRoutesJSON([]byte(strings.Replace(strings.Replace(good, `"12"`, `12`, 1), `"ENVIRONMENT_KIND_PRODUCTION"`, `1`, 1))); err != nil {
		t.Errorf("numeric forms: %v", err)
	}
	for name, doc := range map[string]string{
		"neither spa nor server": strings.Replace(good, `"spa":{"manifestKey":"manifests/r.json"}`, `"x":1`, 1),
		"both spa and server":    strings.Replace(good, `"spa":{`, `"server":{},"spa":{`, 1),
		"revision as bool":       strings.Replace(good, `"12"`, `true`, 1),
		"revision negative":      strings.Replace(good, `"12"`, `"-1"`, 1),
		"unknown kind":           strings.Replace(good, `ENVIRONMENT_KIND_PRODUCTION`, `NOPE`, 1),
		"null routes":            strings.Replace(good, `"routes":[`, `"routes":null,"x":[`, 1),
		"bad timestamp":          strings.Replace(good, `2026-12-08T10:00:00Z`, `yesterday`, 1),
		"not an object":          `[]`,
	} {
		if _, err := ParseRoutesJSON([]byte(doc)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// serde_json escapes only quotes, backslashes and control characters (and
// the Rust edge adds `<`), so U+2028/2029 stay as they are.
func TestEnvJSEscapingMatchesSerde(t *testing.T) {
	got := envJS(map[string]string{"B": "a\u2028b\u2029\"\\\n\t\x01<script>", "A": "é"})
	want := `window.__PLOYD_ENV__ = Object.freeze({"A":"é","B":"a` + "\u2028" + `b` + "\u2029" + `\"\\\n\t\u0001\u003cscript>"});` + "\n"
	if got != want {
		t.Errorf("envJS =\n%q\nwant\n%q", got, want)
	}
}
