// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package release

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The release script refuses what would publish under a wrong name or
// sign the wrong way before it touches docker or a registry.
func TestReleaseScriptRefusesBadInput(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	cases := []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"no registry", []string{"VERSION=v1.0.0"}, []string{"verify"}, "REGISTRY is not set"},
		{"version without v", []string{"REGISTRY=r.example/p", "VERSION=1.0.0"}, []string{"verify"}, "v-prefixed semantic version"},
		{"version not semver", []string{"REGISTRY=r.example/p", "VERSION=v1.0"}, []string{"verify"}, "v-prefixed semantic version"},
		{"unknown sign mode", []string{"REGISTRY=r.example/p", "VERSION=v1.0.0", "SIGN_MODE=none"}, []string{"verify"}, "SIGN_MODE must be keyless or key"},
		{"keyless verify needs an identity", []string{"REGISTRY=r.example/p", "VERSION=v1.0.0-rc.1"}, []string{"verify"}, "CERT_IDENTITY is not set"},
		{"key mode needs a key", []string{"REGISTRY=r.example/p", "VERSION=v1.0.0", "SIGN_MODE=key"}, []string{"verify"}, "COSIGN_KEY is not set"},
		{"unknown step", []string{"REGISTRY=r.example/p", "VERSION=v1.0.0", "SIGN_MODE=key", "COSIGN_KEY=k", "COSIGN_PUBLIC_KEY=p", "OUT=" + t.TempDir()}, []string{"publish"}, "unknown step 'publish'"},
		{"verify before images", []string{"REGISTRY=r.example/p", "VERSION=v1.0.0", "SIGN_MODE=key", "COSIGN_KEY=k", "COSIGN_PUBLIC_KEY=p", "OUT=" + t.TempDir()}, []string{"verify"}, "run the images step first"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command("bash", append([]string{"../../hack/release/release.sh"}, c.args...)...)
			env := []string{}
			for _, kv := range os.Environ() {
				switch strings.SplitN(kv, "=", 2)[0] {
				case "REGISTRY", "VERSION", "SIGN_MODE", "COSIGN_KEY", "COSIGN_PUBLIC_KEY", "CERT_IDENTITY", "OUT":
					continue
				}
				env = append(env, kv)
			}
			cmd.Env = append(env, c.env...)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("release.sh %v succeeded:\n%s", c.args, out)
			}
			if !strings.Contains(string(out), c.want) {
				t.Fatalf("release.sh %v: want %q in:\n%s", c.args, c.want, out)
			}
		})
	}
}
