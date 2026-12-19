// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

// Package release rehearses the release pipeline (WP-34) end to end: the
// steps the tag workflow runs (hack/release/release.sh), against a local
// registry and a throwaway cosign key pair instead of ghcr.io and keyless
// signing. It proves that a release produces signed images with signed
// SBOMs and a signed chart that verify, that a wrong key or an unsigned
// image does not verify, and that rebuilding an image from scratch gives
// the same digest.
//
// Needs docker (with buildx), Go, and a registry:
//
//	docker run -d -p 5000:5000 registry:3.0.0
//	PLOYD_E2E_RELEASE=1 go test -tags e2e -count=1 -timeout 60m -v ./test/release/
//
// PLOYD_RELEASE_REGISTRY (default localhost:5000/ployd-ci) is where it
// pushes; PLOYD_RELEASE_IMAGES narrows the images built and
// PLOYD_RELEASE_REPRO_IMAGES names the ones rebuilt for the digest check.
package release

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const defaultImages = "ployd-api ployd-operator ployd-build ployd-preflight ployd-edge ployd-builder"

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type runner struct {
	t    *testing.T
	root string
	env  []string
}

// must runs a command in the repository root and returns its stdout; a
// failure fails the test.
func (r runner) must(extraEnv []string, name string, args ...string) string {
	r.t.Helper()
	out, _ := r.run(false, extraEnv, name, args...)
	return out
}

// try runs a command that may fail; the error carries its stderr.
func (r runner) try(name string, args ...string) error {
	r.t.Helper()
	_, err := r.run(true, nil, name, args...)
	return err
}

func (r runner) run(allowFail bool, extraEnv []string, name string, args ...string) (string, error) {
	r.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = r.root
	cmd.Env = append(append(os.Environ(), r.env...), extraEnv...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	start := time.Now()
	err := cmd.Run()
	r.t.Logf("%s %s (%s)", name, strings.Join(args, " "), time.Since(start).Round(time.Second))
	if err != nil && !allowFail {
		r.t.Fatalf("%s %s: %v\nstdout:\n%s\nstderr:\n%s", name, strings.Join(args, " "), err, tail(out.String()), tail(errb.String()))
	}
	if err != nil {
		err = fmt.Errorf("%w: %s", err, tail(errb.String()))
	}
	return out.String(), err
}

func tail(s string) string {
	lines := strings.Split(s, "\n")
	if len(lines) > 80 {
		lines = lines[len(lines)-80:]
	}
	return strings.Join(lines, "\n")
}

// refusedSignature fails the test unless err is cosign refusing a
// signature (not, say, an unreachable registry).
func refusedSignature(t *testing.T, what string, err error) {
	t.Helper()
	switch {
	case err == nil:
		t.Errorf("%s verifies", what)
	case !strings.Contains(strings.ToLower(err.Error()), "signature"):
		t.Errorf("%s: failed for another reason than its signature: %v", what, err)
	}
}

// readImages reads images.txt: "<name> <repository>@<digest>" per line.
func readImages(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]string{}
	for l := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || !strings.Contains(f[1], "@sha256:") {
			t.Fatalf("bad line in %s: %q", path, l)
		}
		refs[f[0]] = f[1]
	}
	return refs
}

func digestOf(ref string) string { return ref[strings.Index(ref, "@")+1:] }

func TestReleasePipeline(t *testing.T) {
	if os.Getenv("PLOYD_E2E_RELEASE") != "1" {
		t.Skip("set PLOYD_E2E_RELEASE=1 (needs docker with buildx and a registry)")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	registry := envOr("PLOYD_RELEASE_REGISTRY", "localhost:5000/ployd-ci")
	version := envOr("PLOYD_RELEASE_VERSION", fmt.Sprintf("v0.0.0-ci.%d", time.Now().Unix()))
	images := strings.Fields(envOr("PLOYD_RELEASE_IMAGES", defaultImages))
	tmp := t.TempDir()
	out := filepath.Join(tmp, "out")

	r := runner{t: t, root: root}
	bin := r.must(nil, "hack/release/tools.sh")
	// The pinned tools first, for this process's lookups and the scripts'.
	t.Setenv("PATH", strings.TrimSpace(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.env = []string{"COSIGN_PASSWORD=", "INSECURE_REGISTRY=1"}

	// A throwaway key pair for the release and another one that must not verify it.
	keys := map[string]string{}
	for _, k := range []string{"release", "other"} {
		dir := filepath.Join(tmp, k)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("cosign", "generate-key-pair")
		cmd.Dir = dir
		cmd.Env = append(append(os.Environ(), r.env...), "COSIGN_PASSWORD=")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cosign generate-key-pair: %v\n%s", err, b)
		}
		keys[k] = dir
	}
	release := []string{
		"REGISTRY=" + registry,
		"VERSION=" + version,
		"OUT=" + out,
		"IMAGES=" + strings.Join(images, " "),
		"SIGN_MODE=key",
		"COSIGN_KEY=" + filepath.Join(keys["release"], "cosign.key"),
		"COSIGN_PUBLIC_KEY=" + filepath.Join(keys["release"], "cosign.pub"),
	}

	// The tag workflow's steps, in its order; verify fails on any image,
	// SBOM attestation or chart that does not verify.
	r.must(release, "hack/release/release.sh", "images", "sbom", "sign", "chart", "verify", "notes")

	refs := readImages(t, filepath.Join(out, "images.txt"))
	for _, name := range images {
		if !strings.HasPrefix(refs[name], registry+"/"+name+"@sha256:") {
			t.Errorf("images.txt has %q for %s", refs[name], name)
		}
		if fi, err := os.Stat(filepath.Join(out, "sbom", name+".spdx.json")); err != nil || fi.Size() == 0 {
			t.Errorf("no SBOM for %s: %v", name, err)
		}
	}
	chartRef, err := os.ReadFile(filepath.Join(out, "chart.txt"))
	if err != nil {
		t.Fatal(err)
	}
	chart := strings.TrimSpace(string(chartRef))
	if !strings.HasPrefix(chart, registry+"/charts/ployd@sha256:") {
		t.Fatalf("chart.txt = %q", chart)
	}
	chartVersion := strings.TrimPrefix(version, "v")
	shown := r.must(nil, "helm", "show", "chart", filepath.Join(out, "ployd-"+chartVersion+".tgz"))
	for _, want := range []string{"version: " + chartVersion, "appVersion: " + version} {
		if !slices.Contains(strings.Split(shown, "\n"), want) {
			t.Errorf("packaged Chart.yaml lacks %q:\n%s", want, shown)
		}
	}
	notes, err := os.ReadFile(filepath.Join(out, "notes.md"))
	if err != nil || !strings.HasPrefix(string(notes), "## "+version) {
		t.Errorf("notes.md: %v\n%s", err, notes)
	}

	t.Run("a wrong key does not verify", func(t *testing.T) {
		r := r
		r.t = t
		other := filepath.Join(keys["other"], "cosign.pub")
		for _, ref := range []string{refs[images[0]], chart} {
			err := r.try("cosign", "verify", "--key", other, "--rekor-threshold=0", "--allow-http-registry", ref)
			refusedSignature(t, ref+" with another key", err)
		}
		err := r.try("cosign", "verify-attestation", "--type", "spdxjson", "--key", other,
			"--rekor-threshold=0", "--allow-http-registry", refs[images[0]])
		refusedSignature(t, "the SBOM attestation of "+refs[images[0]]+" with another key", err)
	})

	t.Run("an unsigned image does not verify", func(t *testing.T) {
		r := r
		r.t = t
		// The released image with one label more: a new digest nobody signed.
		tag := registry + "/" + images[0] + ":unsigned-" + chartVersion
		r.must(nil, "crane", "mutate", "--insecure", "--label", "ployd.dev/unsigned=1", "-t", tag, refs[images[0]])
		pub := filepath.Join(keys["release"], "cosign.pub")
		err := r.try("cosign", "verify", "--key", pub, "--rekor-threshold=0", "--allow-http-registry", tag)
		refusedSignature(t, tag+" (never signed)", err)
	})

	t.Run("images are reproducible", func(t *testing.T) {
		r := r
		r.t = t
		var repro []string
		for _, name := range strings.Fields(envOr("PLOYD_RELEASE_REPRO_IMAGES", "ployd-api ployd-edge")) {
			if slices.Contains(images, name) {
				repro = append(repro, name)
			}
		}
		if len(repro) == 0 {
			t.Skip("no image of PLOYD_RELEASE_REPRO_IMAGES was built")
		}
		// A fresh builder (no build cache, no cache mounts) and another
		// repository: the digest must not depend on either.
		builder := "ployd-release-repro"
		t.Cleanup(func() { _ = exec.Command("docker", "buildx", "rm", "-f", builder).Run() })
		reproOut := filepath.Join(tmp, "repro")
		r.must([]string{
			"REGISTRY=" + registry + "-repro",
			"VERSION=" + version,
			"OUT=" + reproOut,
			"IMAGES=" + strings.Join(repro, " "),
			"BUILDX_BUILDER=" + builder,
			"NO_CACHE=1",
			"SIGN_MODE=key",
			"COSIGN_KEY=unused",
			"COSIGN_PUBLIC_KEY=unused",
		}, "hack/release/release.sh", "images")
		again := readImages(t, filepath.Join(reproOut, "images.txt"))
		for _, name := range repro {
			if a, b := digestOf(refs[name]), digestOf(again[name]); a != b {
				t.Errorf("%s is not reproducible: %s, then %s from scratch", name, a, b)
			}
		}
	})
}
