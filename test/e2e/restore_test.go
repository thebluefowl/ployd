// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thebluefowl/ployd/internal/crypto/envelope"
	"github.com/thebluefowl/ployd/internal/installkey"
	"github.com/thebluefowl/ployd/test/fixtures"
)

// WP-32 restore drill (CI job e2e-restore): install with the CNPG
// Postgres and backups on, deploy the fixtures, set env vars, back up,
// DELETE the kind cluster, create a new one, restore (object store, then
// Postgres, then the install key, then helm install with restore values)
// and check every app serves and every env value decrypts, with the
// exported install key and with no other.
//
// The object store must outlive the cluster: SeaweedFS runs as a Docker
// container outside kind (KIND_S3_HOST, hack/kind/s3-host.sh), and the
// cluster was created with KIND_CNPG=1. The test deletes and recreates the
// cluster itself, so it runs only with PLOYD_E2E_RESTORE=1 and alone:
//
//	KIND_CNPG=1 KIND_S3_HOST=ployd-s3 make kind-up kind-load
//	PLOYD_E2E_RESTORE=1 KIND_CNPG=1 KIND_S3_HOST=ployd-s3 \
//	  go test -tags e2e -run TestRestoreDrill -timeout 80m ./test/e2e/
//
// PLOYD_E2E_RESTORE_EXPRESS=0 leaves the Express fixture out even when the
// fake GitHub serves it (its image lives in the in-cluster registry; see
// docs/RESTORE.md, "Images").
func TestRestoreDrill(t *testing.T) {
	if os.Getenv("PLOYD_E2E_RESTORE") != "1" {
		t.Skip("PLOYD_E2E_RESTORE=1 runs the restore drill (it deletes the kind cluster)")
	}
	s3Host := os.Getenv("KIND_S3_HOST")
	if s3Host == "" || os.Getenv("KIND_CNPG") != "1" {
		t.Fatal("the restore drill needs a cluster from KIND_CNPG=1 KIND_S3_HOST=<container> make kind-up")
	}
	root := repoRoot(t)
	cluster := env("KIND_CLUSTER", "ployd")
	s3 := "http://127.0.0.1:" + env("KIND_S3_HOST_PORT", "18333")
	bucket := "ployd"
	mainDomain := env("PLOYD_E2E_MAIN_DOMAIN", "ployd.test")
	// Fresh archive names per run: CNPG refuses to archive into a
	// non-empty folder, and the store keeps earlier runs' archives.
	origin := fmt.Sprintf("drill-%d", time.Now().Unix())
	restored := origin + "-restored"
	keyFile := filepath.Join(t.TempDir(), "ployd-install-key.yaml")
	phase := "install"
	t.Cleanup(func() {
		if t.Failed() {
			dumpDiagnostics(t, "restore-"+phase, cnpgDiagnostics()...)
		}
	})

	// ---- 1. Install with the CNPG Postgres, backups and bucket versioning.
	common := []string{
		"postgres.dev.enabled=false", "postgres.mode=cnpg",
		"backup.enabled=true", "backup.immediate=false",
		"storage.versioning=true",
		// Build pods reach the object store through a NetworkPolicy that
		// allows the in-cluster SeaweedFS pods only; here the store is a
		// container on the kind network (a blocked private address).
		"build.networkPolicy.enabled=false",
	}
	installForRestore(t, append(common, "backup.serverName="+origin)...)

	if v := httpGet(t, s3+"/"+bucket+"?versioning"); !strings.Contains(v, "<Status>Enabled</Status>") {
		t.Errorf("bucket versioning is not enabled: %s", v)
	}
	pc := run(t, 30*time.Second, "kubectl", "get", "ploydconfig", "ployd", "-o",
		"jsonpath={.spec.backup.enabled} {.spec.backup.objectStore.path}")
	if pc != "true s3://"+bucket+"/backups/postgres" {
		t.Errorf("PloydConfig spec.backup = %q", pc)
	}

	// ---- 2. Deploy the fixtures and set env vars.
	phase = "deploy"
	api, gh := drillClients(t)
	team := firstTeam(t, api)
	apps := []drillApp{{repo: fixtureRepo, slug: projectSlug, text: fixtures.ViteSPAText}}
	if os.Getenv("PLOYD_E2E_RESTORE_EXPRESS") != "0" && fakeHasRepo(t, gh, "acme/express-app") {
		apps = append(apps, drillApp{repo: "acme/express-app", slug: "express-app"})
	} else {
		t.Log("Express fixture not deployed (not served by the fake GitHub, or PLOYD_E2E_RESTORE_EXPRESS=0)")
	}
	client := edgeClient(t)
	for i := range apps {
		a := &apps[i]
		a.project = createProject(t, api, gh, team, a.repo, a.slug)
		sha := fakePush(t, gh, map[string]any{"repo": a.repo, "branch": "main"})
		waitForBuild(t, api, a.project.ID, sha)
		a.page = waitForPage(t, client, "https://"+a.slug+"."+mainDomain+"/", a.text)
	}
	vars := map[string]string{"DRILL_SECRET": "s-" + randomHex(t), "DRILL_BUILD_TOKEN": "b-" + randomHex(t)}
	varIDs := map[string]string{}
	for key, value := range vars {
		kind := "runtime"
		if key == "DRILL_BUILD_TOKEN" {
			kind = "build"
		}
		var v struct {
			ID string `json:"id"`
		}
		api.must(t, http.StatusCreated, http.MethodPost, "/api/v1/projects/"+apps[0].project.ID+"/env-vars",
			map[string]any{"key": key, "value": value, "kind": kind, "scope": "production"}, &v)
		varIDs[key] = v.ID
	}

	// ---- 3. Export the install key (what the admin stores outside).
	phase = "backup"
	out, err := exec.Command("bash", filepath.Join(root, "hack", "export-install-key.sh"), "-n", namespace, "-r", release).Output()
	if err != nil {
		t.Fatalf("export-install-key.sh: %v", err)
	}
	if err := os.WriteFile(keyFile, out, 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := installkey.Parse(out)
	if err != nil {
		t.Fatalf("the exported install key does not parse: %v\n", err)
	}
	keyID, _, _ := keys.Current(context.Background())

	// ---- 4. Back up: an on-demand base backup (WAL archiving runs all
	// along), complete and in the store.
	backupName := origin + "-manual"
	kubectlApply(t, fmt.Sprintf(`apiVersion: postgresql.cnpg.io/v1
kind: Backup
metadata:
  name: %s
  namespace: %s
spec:
  cluster:
    name: ployd-pg
  method: plugin
  pluginConfiguration:
    name: barman-cloud.cloudnative-pg.io
`, backupName, namespace))
	waitFor(t, 10*time.Minute, "backup "+backupName+" to complete", func() error {
		out, err := runE(30*time.Second, "kubectl", "-n", namespace, "get", "backup.postgresql.cnpg.io", backupName,
			"-o", "jsonpath={.status.phase} {.status.error}")
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		if strings.HasPrefix(out, "failed") {
			t.Fatalf("backup failed: %s", out)
		}
		if !strings.HasPrefix(out, "completed") {
			return fmt.Errorf("phase %q", out)
		}
		return nil
	})
	// Archive the WAL holding the last writes too (recovery replays it).
	primary := cnpgPrimary(t)
	run(t, time.Minute, "kubectl", "-n", namespace, "exec", primary, "-c", "postgres", "--",
		"psql", "-d", "ployd", "-tAc", "select pg_switch_wal()")
	for _, prefix := range []string{"base/", "wals/"} {
		p := "backups/postgres/" + origin + "/" + prefix
		waitFor(t, 3*time.Minute, "objects under "+p, func() error {
			if l := httpGet(t, s3+"/"+bucket+"?list-type=2&prefix="+p); !strings.Contains(l, "<Key>") {
				return fmt.Errorf("none yet")
			}
			return nil
		})
	}

	// ---- 5. Lose the cluster. Only the object store and the key file
	// survive.
	phase = "destroy"
	run(t, 5*time.Minute, "kind", "delete", "cluster", "--name", cluster)

	// ---- 6. A new cluster: object store (still on the host), Postgres
	// from the archive, the install key, then helm install.
	phase = "new-cluster"
	cmd := exec.Command("bash", filepath.Join(root, "hack", "kind-up.sh"))
	cmd.Env = append(os.Environ(), "KIND_CNPG=1", "KIND_S3_HOST="+s3Host, "KIND_CLUSTER="+cluster)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kind-up: %v\n%s", err, b)
	}
	load := exec.Command("make", "kind-load", "KIND_CLUSTER="+cluster)
	load.Dir = root
	if b, err := load.CombinedOutput(); err != nil {
		t.Fatalf("make kind-load: %v\n%s", err, b)
	}

	phase = "restore"
	run(t, time.Minute, "kubectl", "create", "namespace", namespace)
	run(t, time.Minute, "kubectl", "create", "-f", keyFile)
	installForRestore(t, append(common, "backup.serverName="+restored,
		"restore.enabled=true", "restore.serverName="+origin, "secrets.installKeyId="+keyID)...)

	// The chart kept the exported key, not a new one.
	for id, want := range secretData(t) {
		if exported := exportedEntry(t, out, id); exported != want {
			t.Errorf("install key entry %q changed by the restore install", id)
		}
	}

	// ---- 7. Every app serves, from CRs the operator rebuilt from Postgres.
	phase = "verify"
	api, _ = drillClients(t)
	waitFor(t, 3*time.Minute, "the restored API to accept the bootstrap token", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})
	client = edgeClient(t)
	for _, a := range apps {
		p := findProject(t, api, firstTeam(t, api), a.slug)
		if p.ID != a.project.ID {
			t.Errorf("project %s has id %s after the restore, was %s", a.slug, p.ID, a.project.ID)
		}
		want := a.text
		if want == "" {
			want = firstLine(a.page)
		}
		waitForPage(t, client, "https://"+a.slug+"."+mainDomain+"/", want)
	}
	if crs := run(t, 30*time.Second, "kubectl", "get", "projects.ployd.dev,environments.ployd.dev,releases.ployd.dev", "-A", "-o", "name"); strings.Count(crs, "\n") < 3*len(apps) {
		t.Errorf("the operator did not rebuild the CRs from Postgres:\n%s", crs)
	}

	// ---- 8. Env values decrypt with the restored install key: the API
	// opens each one (an update re-reads the sealed value) ...
	for key, id := range varIDs {
		kind := "runtime"
		if key == "DRILL_BUILD_TOKEN" {
			kind = "build"
		}
		api.must(t, http.StatusOK, http.MethodPatch, "/api/v1/env-vars/"+id, map[string]any{"kind": kind}, nil)
	}
	// ... the restored rows hold the values set before the backup, opened
	// with the exported key, and NOT with any other key.
	other, err := envelope.NewStaticKeys(keyID, map[string][]byte{keyID: randomKey(t)})
	if err != nil {
		t.Fatal(err)
	}
	primary = cnpgPrimary(t)
	for key, want := range vars {
		id := varIDs[key]
		raw := strings.TrimSpace(run(t, time.Minute, "kubectl", "-n", namespace, "exec", primary, "-c", "postgres", "--",
			"psql", "-d", "ployd", "-tAc", "select encode(value_encrypted, 'base64') from env_vars where id = '"+id+"'"))
		sealed, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(raw, "\n", ""))
		if err != nil || len(sealed) == 0 {
			t.Fatalf("env var %s not in the restored database: %q %v", key, raw, err)
		}
		aad := []byte("env_vars.value_encrypted:" + id)
		got, err := envelope.NewLocal(keys).Open(context.Background(), sealed, aad)
		if err != nil || string(got) != want {
			t.Errorf("%s with the exported key: %q %v, want %q", key, got, err, want)
		}
		if pt, err := envelope.NewLocal(other).Open(context.Background(), sealed, aad); err == nil {
			t.Errorf("%s opened without the install key: %q", key, pt)
		}
	}
	t.Logf("restored %d app(s) and %d env var(s) from archive %s into %s", len(apps), len(vars), origin, restored)
}

type drillApp struct {
	repo, slug, text string
	project          project
	page             string
}

// installForRestore installs the chart with values-kind plus sets and
// waits for the CNPG cluster and every Deployment.
func installForRestore(t *testing.T, sets ...string) {
	t.Helper()
	chart := filepath.Join(repoRoot(t), "charts", "ployd")
	args := []string{"upgrade", "--install", release, chart, "--namespace", namespace, "--create-namespace",
		"-f", filepath.Join(chart, "values-kind.yaml"),
		"--set", "image.repository=" + env("PLOYD_IMAGE_REPO", "ployd.local"),
		"--set", "image.tag=" + env("PLOYD_IMAGE_TAG", "e2e"),
		"--set", "image.pullPolicy=Never",
		"--timeout", "12m"}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	if out, err := runE(13*time.Minute, "helm", args...); err != nil {
		t.Fatalf("helm install: %v\n%s", err, out)
	}
	// Recovery (or initdb) first: the components wait for ployd-pg-app.
	run(t, 16*time.Minute, "kubectl", "-n", namespace, "wait", "--for=condition=Ready",
		"cluster.postgresql.cnpg.io/ployd-pg", "--timeout=15m")
	run(t, 11*time.Minute, "kubectl", "-n", namespace, "wait", "--for=condition=Available",
		"deployment", "--all", "--timeout=10m")
}

func drillClients(t *testing.T) (*apiClient, *forward) {
	t.Helper()
	api := &apiClient{
		fw:    portForward(t, namespace, "svc/"+release+"-api", 80),
		token: env("PLOYD_E2E_BOOTSTRAP_TOKEN", "ployd-dev-bootstrap-token-e2e"),
		http:  &http.Client{Timeout: 30 * time.Second},
	}
	gh := portForward(t, namespace, "svc/ployd-fake-github", 80)
	waitFor(t, 2*time.Minute, "the API to accept the bootstrap token", func() error {
		code, b, err := api.do(http.MethodGet, "/api/v1/me", nil, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("%d %w %s", code, err, b)
		}
		return nil
	})
	return api, gh
}

func firstTeam(t *testing.T, api *apiClient) string {
	t.Helper()
	var teams struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	api.must(t, http.StatusOK, http.MethodGet, "/api/v1/teams", nil, &teams)
	if len(teams.Items) == 0 {
		t.Fatal("the bootstrap user has no team")
	}
	return teams.Items[0].ID
}

func createProject(t *testing.T, api *apiClient, gh *forward, team, repo, slug string) project {
	t.Helper()
	owner, name, _ := strings.Cut(repo, "/")
	var p project
	code, body, err := api.do(http.MethodPost, "/api/v1/teams/"+team+"/projects", map[string]any{
		"name": slug, "slug": slug,
		"repo": map[string]any{"owner": owner, "name": name, "installationId": fakeInstallation(t, gh, repo)},
	}, &p)
	switch {
	case err == nil && code == http.StatusCreated:
		return p
	case err == nil && code == http.StatusConflict:
		return findProject(t, api, team, slug)
	}
	t.Fatalf("create project %s: %d %v\n%s", slug, code, err, body)
	return p
}

// fakeHasRepo says whether the fake GitHub serves repo (a fixture another
// package adds may not be merged yet).
func fakeHasRepo(t *testing.T, gh *forward, repo string) bool {
	t.Helper()
	b := httpGet(t, "http://"+gh.addr()+"/__fake/state")
	return strings.Contains(b, `"fullName":"`+repo+`"`)
}

func httpGet(t *testing.T, u string) string {
	t.Helper()
	resp, err := http.Get(u) //nolint:gosec,noctx // test URLs
	if err != nil {
		t.Fatalf("GET %s: %v", u, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return string(b)
}

func kubectlApply(t *testing.T, manifest string) {
	t.Helper()
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kubectl apply: %v\n%s\n%s", err, b, manifest)
	}
}

// cnpgPrimary is the pod of the CNPG cluster's current primary.
func cnpgPrimary(t *testing.T) string {
	t.Helper()
	p := strings.TrimSpace(run(t, 30*time.Second, "kubectl", "-n", namespace, "get",
		"cluster.postgresql.cnpg.io", "ployd-pg", "-o", "jsonpath={.status.currentPrimary}"))
	if p == "" {
		t.Fatal("the CNPG cluster has no current primary")
	}
	return p
}

// secretData is the live ployd-install-key Secret's data (base64 values).
func secretData(t *testing.T) map[string]string {
	t.Helper()
	out := run(t, 30*time.Second, "kubectl", "-n", namespace, "get", "secret", installkey.SecretName,
		"-o", `go-template={{range $k, $v := .data}}{{$k}}={{$v}}{{"\n"}}{{end}}`)
	m := map[string]string{}
	for _, l := range strings.Fields(out) {
		k, v, _ := strings.Cut(l, "=")
		m[k] = v
	}
	return m
}

// exportedEntry is a data entry of the exported manifest.
func exportedEntry(t *testing.T, manifest []byte, id string) string {
	t.Helper()
	for _, l := range strings.Split(string(manifest), "\n") {
		if v, ok := strings.CutPrefix(l, "  "+id+": "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func randomKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, envelope.KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func randomHex(t *testing.T) string {
	t.Helper()
	return hex.EncodeToString(randomKey(t)[:12])
}

func firstLine(page string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(page), "\n")
	if len(line) > 80 {
		line = line[:80]
	}
	return line
}

// cnpgDiagnostics is the CNPG side of a failed drill.
func cnpgDiagnostics() []string {
	var out []string
	for _, args := range [][]string{
		{"get", "clusters.postgresql.cnpg.io,backups.postgresql.cnpg.io,scheduledbackups.postgresql.cnpg.io,objectstores.barmancloud.cnpg.io", "-A", "-o", "yaml"},
		{"-n", "cnpg-system", "logs", "deploy/cnpg-controller-manager", "--tail=200"},
		{"-n", namespace, "logs", "-l", "cnpg.io/cluster=ployd-pg", "--all-containers", "--prefix", "--tail=200"},
	} {
		o, _ := runE(60*time.Second, "kubectl", args...)
		out = append(out, "===== kubectl "+strings.Join(args, " ")+"\n"+o)
	}
	return out
}
