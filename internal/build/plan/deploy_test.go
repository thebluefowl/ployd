// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package plan_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/thebluefowl/ployd/internal/build/buildtest"
	"github.com/thebluefowl/ployd/internal/build/plan"
	"github.com/thebluefowl/ployd/internal/build/source"
)

const serverPkg = `{"scripts":{"start":"node server.js"},"dependencies":{"express":"5"}}`

// WP-30: [deploy] pre reaches the plan, and so the release's resolved
// config, in ployd.schema.json's shape (deploy.pre, deploy.pre_timeout),
// which is what ployd-operator reads.
func TestDeployPre(t *testing.T) {
	p := resolve(t, map[string]string{"package.json": serverPkg,
		"ployd.toml": "[deploy]\npre = \"  npm run migrate \"\npre_timeout = \"15m\"\n"}, plan.Project{})
	if p.Deploy == nil || p.Deploy.Pre != "npm run migrate" || p.Deploy.PreTimeout != "15m" {
		t.Fatalf("deploy %+v", p.Deploy)
	}
	b, _ := json.Marshal(p)
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	d, _ := cfg["deploy"].(map[string]any)
	if d["pre"] != "npm run migrate" || d["pre_timeout"] != "15m" {
		t.Fatalf("resolved config deploy: %v", cfg["deploy"])
	}
	// No [deploy]: nothing in the plan.
	if p := resolve(t, map[string]string{"package.json": serverPkg}, plan.Project{}); p.Deploy != nil {
		t.Fatalf("deploy without [deploy]: %+v", p.Deploy)
	}
}

func TestDeployPreRefused(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"bad timeout":      {"package.json": serverPkg, "ployd.toml": "[deploy]\npre = \"x\"\npre_timeout = \"soon\"\n"},
		"zero timeout":     {"package.json": serverPkg, "ployd.toml": "[deploy]\npre = \"x\"\npre_timeout = \"0s\"\n"},
		"huge timeout":     {"package.json": serverPkg, "ployd.toml": "[deploy]\npre = \"x\"\npre_timeout = \"48h\"\n"},
		"timeout, no pre":  {"package.json": serverPkg, "ployd.toml": "[deploy]\npre_timeout = \"5m\"\n"},
		"spa has no image": {"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"7"}}`, "ployd.toml": "[deploy]\npre = \"x\"\n"},
	} {
		s, _ := source.ReadSnapshot(bytes.NewReader(buildtest.TarGz(t, files)))
		if _, err := plan.Resolve(s, plan.Project{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
