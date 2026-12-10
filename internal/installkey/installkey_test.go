// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package installkey_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/installkey"
)

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, envelope.KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

// secretData is a ployd-install-key Secret's data as the chart writes it:
// each key file is the key in base64, and the API base64s it again.
func secretData(current string, keys map[string][]byte) map[string]string {
	d := map[string]string{"current": base64.StdEncoding.EncodeToString([]byte(current))}
	for id, k := range keys {
		d[id] = base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString(k)))
	}
	return d
}

func repoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

// exportWithFakeKubectl runs hack/export-install-key.sh with a kubectl that
// answers the script's go-template query from data.
func exportWithFakeKubectl(t *testing.T, data map[string]string) []byte {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	dir := t.TempDir()
	var lines strings.Builder
	for k, v := range data {
		lines.WriteString("  " + k + ": " + v + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "kubectl")
	script := "#!/usr/bin/env bash\n" +
		"[[ \"$*\" == *\"-n ployd-system get secret ployd-install-key\"* ]] || { echo \"unexpected: $*\" >&2; exit 1; }\n" +
		"cat " + filepath.Join(dir, "out") + "\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil { //nolint:gosec // test helper script
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "hack", "export-install-key.sh"), "-n", "ployd-system", "-r", "ployd")
	cmd.Env = append(os.Environ(), "KUBECTL="+fake)
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = string(ee.Stderr)
		}
		t.Fatalf("export-install-key.sh: %v\n%s", err, stderr)
	}
	return out
}

// Acceptance (WP-32): the exported install key opens what the install
// sealed, and a backup's secrets stay unreadable with any other key.
func TestExportedKeyOpensSecretsAndNothingElseDoes(t *testing.T) {
	ctx := context.Background()
	old, cur := randomKey(t), randomKey(t)
	data := secretData("k2", map[string][]byte{"k1": old, "k2": cur})

	// What the install sealed with its keys (k1 before a rotation, k2 now);
	// the AAD is the env_vars row, as internal/db seals it.
	installKeys, err := envelope.NewStaticKeys("k1", map[string][]byte{"k1": old, "k2": cur})
	if err != nil {
		t.Fatal(err)
	}
	const aad = "env_vars.value_encrypted:var_00000000000000000000000001"
	sealedOld, err := envelope.NewLocal(installKeys).Seal(ctx, []byte("before rotation"), []byte(aad))
	if err != nil {
		t.Fatal(err)
	}
	installKeys2, _ := envelope.NewStaticKeys("k2", map[string][]byte{"k1": old, "k2": cur})
	sealedNew, err := envelope.NewLocal(installKeys2).Seal(ctx, []byte("s3cr3t"), []byte(aad))
	if err != nil {
		t.Fatal(err)
	}

	manifest := exportWithFakeKubectl(t, data)
	for _, want := range []string{"kind: Secret", "name: ployd-install-key", "meta.helm.sh/release-name: ployd", "helm.sh/resource-policy: keep", "--set secrets.installKeyId=k2"} {
		if !strings.Contains(string(manifest), want) {
			t.Errorf("export lacks %q:\n%s", want, manifest)
		}
	}
	keys, err := installkey.Parse(manifest)
	if err != nil {
		t.Fatalf("parse export: %v\n%s", err, manifest)
	}
	env := envelope.NewLocal(keys)
	for sealed, want := range map[string]string{string(sealedOld): "before rotation", string(sealedNew): "s3cr3t"} {
		got, err := env.Open(ctx, []byte(sealed), []byte(aad))
		if err != nil || string(got) != want {
			t.Errorf("open with the exported key: %q, %v; want %q", got, err, want)
		}
	}

	// A fresh install key (what a restore without the export would get)
	// opens nothing, under the same key ids or not.
	for _, id := range []string{"k1", "k2"} {
		other, _ := envelope.NewStaticKeys(id, map[string][]byte{id: randomKey(t)})
		for _, sealed := range [][]byte{sealedOld, sealedNew} {
			if pt, err := envelope.NewLocal(other).Open(ctx, sealed, []byte(aad)); err == nil {
				t.Errorf("a different %s key opened a secret: %q", id, pt)
			}
		}
	}
	// The right key with another row's AAD does not open it either.
	if _, err := env.Open(ctx, sealedNew, []byte("env_vars.value_encrypted:var_other")); err == nil {
		t.Error("opened with another row's AAD")
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]string{
		"not a secret": "kind: ConfigMap\nmetadata: {name: ployd-install-key}\n",
		"other secret": "kind: Secret\nmetadata: {name: other}\ndata: {current: azE=}\n",
		"no current":   "kind: Secret\nmetadata: {name: ployd-install-key}\ndata: {k1: " + base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString(make([]byte, 32)))) + "}\n",
		"short key":    "kind: Secret\nmetadata: {name: ployd-install-key}\ndata: {current: azE=, k1: " + base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString(make([]byte, 8)))) + "}\n",
	}
	for name, m := range cases {
		if _, err := installkey.Parse([]byte(m)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}
