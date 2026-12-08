// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package build_test

import (
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/build"
)

func baseInputs() build.KeyInputs {
	return build.KeyInputs{
		Tree:            "tree-1",
		Config:          map[string]any{"framework": "vite", "output": "dist"},
		BuildEnv:        map[string]string{"VITE_API": "https://api.example.com", "TOKEN": "s3cr3t-value"},
		NodeVersion:     "24",
		BuilderVersion:  "v0.1.0",
		BaseImageDigest: "sha256:aaaa",
	}
}

func mustKey(t *testing.T, in build.KeyInputs) string {
	t.Helper()
	k, err := build.Key(in)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKeyIsStable(t *testing.T) {
	a, b := mustKey(t, baseInputs()), mustKey(t, baseInputs())
	if a != b {
		t.Fatalf("same inputs, different keys: %s %s", a, b)
	}
	if !strings.HasPrefix(a, build.KeyVersion+"-") || len(a) != len(build.KeyVersion)+1+64 {
		t.Fatalf("key format: %s", a)
	}
	if strings.Contains(a, "s3cr3t") {
		t.Fatal("key leaks an env value")
	}
}

// WP-05 acceptance: changing the Node version, the builder (Railpack)
// version or the base image digest changes the build key. So does every
// other input.
func TestKeyChangesWithEveryInput(t *testing.T) {
	base := mustKey(t, baseInputs())
	cases := map[string]func(*build.KeyInputs){
		"node version":      func(in *build.KeyInputs) { in.NodeVersion = "22" },
		"builder version":   func(in *build.KeyInputs) { in.BuilderVersion = "v0.1.1" },
		"base image digest": func(in *build.KeyInputs) { in.BaseImageDigest = "sha256:bbbb" },
		"tree":              func(in *build.KeyInputs) { in.Tree = "tree-2" },
		"config":            func(in *build.KeyInputs) { in.Config = map[string]any{"framework": "vite", "output": "build"} },
		"env value":         func(in *build.KeyInputs) { in.BuildEnv["TOKEN"] = "other" },
		"env name":          func(in *build.KeyInputs) { in.BuildEnv["EXTRA"] = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			in := baseInputs()
			mutate(&in)
			if mustKey(t, in) == base {
				t.Fatalf("changing the %s kept the key", name)
			}
		})
	}
}

func TestKeyFieldsDoNotCollide(t *testing.T) {
	a := baseInputs()
	a.NodeVersion, a.BuilderVersion = "24", "v1"
	b := baseInputs()
	b.NodeVersion, b.BuilderVersion = "24v", "1"
	if mustKey(t, a) == mustKey(t, b) {
		t.Fatal("concatenation collision")
	}
}
