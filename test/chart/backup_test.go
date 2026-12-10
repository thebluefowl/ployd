// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package chart renders charts/ployd with `helm template` and checks what
// WP-32 (backup and restore) renders. It skips when helm is not installed,
// unless PLOYD_REQUIRE_HELM is set (the chart-backup CI job sets it).
package chart

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type object = map[string]any

func chartDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "charts", "ployd")
}

func helmBin(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("HELM"); p != "" {
		return p
	}
	p, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("PLOYD_REQUIRE_HELM") != "" {
			t.Fatal("helm is not installed")
		}
		t.Skip("helm is not installed")
	}
	return p
}

// render runs helm template with values-kind.yaml and sets; it returns the
// objects, or the error output when helm fails.
func render(t *testing.T, sets ...string) ([]object, string) {
	t.Helper()
	return renderWith(t, []string{filepath.Join(chartDir(), "values-kind.yaml")}, nil, sets...)
}

// renderWith is render with other values files and extra helm flags.
func renderWith(t *testing.T, files, flags []string, sets ...string) ([]object, string) {
	t.Helper()
	args := []string{"template", "ployd", chartDir(), "-n", "ployd-system", "--kube-version", "1.33.0"}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	args = append(args, flags...)
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	cmd := exec.Command(helmBin(t), args...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, stderr.String()
	}
	var objs []object
	for _, doc := range strings.Split(out.String(), "\n---") {
		var o object
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("parse rendered YAML: %v\n%s", err, doc)
		}
		if o != nil {
			objs = append(objs, o)
		}
	}
	return objs, ""
}

func mustRender(t *testing.T, sets ...string) []object {
	t.Helper()
	objs, errOut := render(t, sets...)
	if errOut != "" {
		t.Fatalf("helm template %v: %s", sets, errOut)
	}
	return objs
}

func find(objs []object, kind, name string) object {
	for _, o := range objs {
		if o["kind"] == kind && get(o, "metadata.name") == name {
			return o
		}
	}
	return nil
}

// get walks a dotted path; [n] indexes a list.
func get(o any, path string) any {
	cur := o
	for _, part := range strings.Split(path, ".") {
		idx := -1
		if i := strings.Index(part, "["); i >= 0 {
			_, _ = fmt.Sscanf(part[i:], "[%d]", &idx)
			part = part[:i]
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[part]
		if idx >= 0 {
			l, ok := cur.([]any)
			if !ok || idx >= len(l) {
				return nil
			}
			cur = l[idx]
		}
	}
	return cur
}

func expect(t *testing.T, o object, path string, want any) {
	t.Helper()
	if o == nil {
		t.Fatalf("object missing (want %s = %v)", path, want)
	}
	if got := get(o, path); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s %s: %s = %v, want %v", o["kind"], get(o, "metadata.name"), path, got, want)
	}
}

// databaseSecret is the Secret and key PLOYD_DATABASE_URL comes from in
// the api Deployment.
func databaseSecret(t *testing.T, objs []object) (string, string) {
	t.Helper()
	for _, o := range objs {
		if o["kind"] != "Deployment" {
			continue
		}
		cs, _ := get(o, "spec.template.spec.containers").([]any)
		for _, c := range cs {
			envs, _ := get(c, "env").([]any)
			for _, e := range envs {
				if get(e, "name") == "PLOYD_DATABASE_URL" {
					return fmt.Sprint(get(e, "valueFrom.secretKeyRef.name")), fmt.Sprint(get(e, "valueFrom.secretKeyRef.key"))
				}
			}
		}
	}
	t.Fatal("no Deployment reads PLOYD_DATABASE_URL")
	return "", ""
}

var cnpg = []string{"postgres.dev.enabled=false", "postgres.mode=cnpg"}

// Acceptance (WP-32): CNPG continuous backup to object storage: a Cluster
// archiving WAL through the barman-cloud plugin, the ObjectStore and a
// ScheduledBackup, components on the ployd-pg-app Secret, and the
// settings mirrored into PloydConfig spec.backup.
func TestCNPGContinuousBackup(t *testing.T) {
	objs := mustRender(t, append(cnpg, "backup.enabled=true", "backup.schedule=0 30 2 * * *", "backup.retention=14d")...)

	cl := find(objs, "Cluster", "ployd-pg")
	expect(t, cl, "apiVersion", "postgresql.cnpg.io/v1")
	expect(t, cl, "spec.bootstrap.initdb.database", "ployd")
	expect(t, cl, "spec.bootstrap.initdb.owner", "ployd")
	expect(t, cl, "spec.plugins[0].name", "barman-cloud.cloudnative-pg.io")
	expect(t, cl, "spec.plugins[0].isWALArchiver", true)
	expect(t, cl, "spec.plugins[0].parameters.barmanObjectName", "ployd-pg-backup")
	expect(t, cl, "spec.plugins[0].parameters.serverName", "ployd-pg")
	if get(cl, "spec.bootstrap.recovery") != nil {
		t.Error("recovery rendered without restore.enabled")
	}

	st := find(objs, "ObjectStore", "ployd-pg-backup")
	expect(t, st, "apiVersion", "barmancloud.cnpg.io/v1")
	expect(t, st, "spec.retentionPolicy", "14d")
	expect(t, st, "spec.configuration.destinationPath", "s3://ployd/backups/postgres")
	expect(t, st, "spec.configuration.endpointURL", "http://seaweedfs.seaweedfs.svc:8333")
	expect(t, st, "spec.configuration.s3Credentials.accessKeyId.name", "ployd-s3")
	expect(t, st, "spec.configuration.s3Credentials.secretAccessKey.key", "secret-access-key")

	sb := find(objs, "ScheduledBackup", "ployd-pg-scheduled")
	expect(t, sb, "spec.schedule", "0 30 2 * * *")
	expect(t, sb, "spec.cluster.name", "ployd-pg")
	expect(t, sb, "spec.method", "plugin")
	expect(t, sb, "spec.pluginConfiguration.name", "barman-cloud.cloudnative-pg.io")

	if name, key := databaseSecret(t, objs); name != "ployd-pg-app" || key != "uri" {
		t.Errorf("PLOYD_DATABASE_URL from %s/%s, want ployd-pg-app/uri", name, key)
	}
	if find(objs, "Deployment", "ployd-postgres") != nil {
		t.Error("the dev Postgres is rendered in cnpg mode")
	}

	pc := find(objs, "PloydConfig", "ployd")
	expect(t, pc, "spec.backup.enabled", true)
	expect(t, pc, "spec.backup.schedule", "0 30 2 * * *")
	expect(t, pc, "spec.backup.retention", "14d")
	expect(t, pc, "spec.backup.objectStore.path", "s3://ployd/backups/postgres")
}

// Acceptance (WP-32): restore values bootstrap the Cluster by recovery
// from the old archive and archive under a new name.
func TestCNPGRestore(t *testing.T) {
	objs := mustRender(t, append(cnpg, "backup.enabled=true", "backup.serverName=ployd-pg-r1",
		"restore.enabled=true", "restore.serverName=ployd-pg", "restore.targetTime=2026-12-09T10:00:00Z",
		"backup.objectStore.path=s3://backups/ployd/")...)
	cl := find(objs, "Cluster", "ployd-pg")
	expect(t, cl, "spec.bootstrap.recovery.source", "origin")
	expect(t, cl, "spec.bootstrap.recovery.database", "ployd")
	expect(t, cl, "spec.bootstrap.recovery.recoveryTarget.targetTime", "2026-12-09T10:00:00Z")
	if get(cl, "spec.bootstrap.initdb") != nil {
		t.Error("initdb rendered with restore.enabled")
	}
	expect(t, cl, "spec.externalClusters[0].name", "origin")
	expect(t, cl, "spec.externalClusters[0].plugin.name", "barman-cloud.cloudnative-pg.io")
	expect(t, cl, "spec.externalClusters[0].plugin.parameters.barmanObjectName", "ployd-pg-backup")
	expect(t, cl, "spec.externalClusters[0].plugin.parameters.serverName", "ployd-pg")
	expect(t, cl, "spec.plugins[0].parameters.serverName", "ployd-pg-r1")
	expect(t, find(objs, "ObjectStore", "ployd-pg-backup"), "spec.configuration.destinationPath", "s3://backups/ployd")

	// Restore with backups off still needs the ObjectStore to read from.
	objs = mustRender(t, append(cnpg, "restore.enabled=true")...)
	if find(objs, "ObjectStore", "ployd-pg-backup") == nil {
		t.Error("no ObjectStore to recover from")
	}
	if find(objs, "ScheduledBackup", "ployd-pg-scheduled") != nil {
		t.Error("ScheduledBackup rendered with backup.enabled=false")
	}
}

// postgres.mode is the one switch (WP-10): cnpg wins over the older
// postgres.dev.enabled, so no dev Postgres runs beside the Cluster.
func TestCNPGModeWinsOverDevEnabled(t *testing.T) {
	objs := mustRender(t, "postgres.mode=cnpg", "postgres.dev.enabled=true")
	if find(objs, "Cluster", "ployd-pg") == nil {
		t.Error("no Cluster ployd-pg with postgres.mode=cnpg")
	}
	for _, o := range objs {
		name, _ := get(o, "metadata.name").(string)
		if (o["kind"] == "Deployment" || o["kind"] == "StatefulSet") && strings.Contains(name, "postgres") {
			t.Errorf("dev Postgres %v %s rendered with postgres.mode=cnpg", o["kind"], name)
		}
	}
}

func TestBackupValuesRefused(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		sets       []string
	}{
		{"restore archiving into its source", "must differ", append(cnpg, "backup.enabled=true", "restore.enabled=true")},
		{"restore without cnpg", "needs postgres.mode cnpg", []string{"restore.enabled=true"}},
		{"path not s3://", "s3://<bucket>", append(cnpg, "backup.enabled=true", "backup.objectStore.path=/var/backups")},
	} {
		if _, errOut := render(t, tc.sets...); !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: helm said %q, want it to mention %q", tc.name, errOut, tc.want)
		}
	}
}

// Without credentials the ObjectStore uses the pod's IAM role.
func TestBackupIAMRole(t *testing.T) {
	objs := mustRender(t, append(cnpg, "backup.enabled=true", "storage.accessKeyId=", "storage.endpoint=")...)
	st := find(objs, "ObjectStore", "ployd-pg-backup")
	expect(t, st, "spec.configuration.s3Credentials.inheritFromIAMRole", true)
	if get(st, "spec.configuration.endpointURL") != nil {
		t.Error("endpointURL rendered with no endpoint")
	}
}

// The default (dev) install is unchanged: no CNPG objects, the database
// Secret as before.
func TestDevModeUnchanged(t *testing.T) {
	objs := mustRender(t)
	for _, kind := range []string{"Cluster", "ObjectStore", "ScheduledBackup"} {
		for _, o := range objs {
			if o["kind"] == kind {
				t.Errorf("%s rendered in dev mode", kind)
			}
		}
	}
	if name, key := databaseSecret(t, objs); name != "ployd-database" || key != "url" {
		t.Errorf("PLOYD_DATABASE_URL from %s/%s, want ployd-database/url", name, key)
	}
	expect(t, find(objs, "PloydConfig", "ployd"), "spec.backup.enabled", false)
	if find(objs, "Job", "ployd-bucket-versioning") != nil {
		t.Error("versioning Job rendered with storage.versioning=false")
	}
}

// Acceptance (WP-32): versioning on the object store bucket.
func TestBucketVersioningJob(t *testing.T) {
	objs := mustRender(t, "storage.versioning=true")
	j := find(objs, "Job", "ployd-bucket-versioning")
	ann, _ := get(j, "metadata.annotations").(map[string]any)
	if ann["helm.sh/hook"] != "pre-install,pre-upgrade" || ann["helm.sh/hook-weight"] != "1" {
		t.Errorf("hook annotations %v", ann)
	}
	c := get(j, "spec.template.spec.containers[0]")
	script := fmt.Sprint(get(c, "command"))
	if !strings.Contains(script, "<Status>Enabled</Status>") {
		t.Errorf("the Job does not enable versioning: %s", script)
	}
	envs, _ := get(c, "env").([]any)
	if len(envs) == 0 || get(envs[0], "value") != "http://seaweedfs.seaweedfs.svc:8333/ployd?versioning" {
		t.Errorf("URL env %v", envs)
	}
}

// registry.dev.storage.objectStore keeps server-app images in the object
// store (they outlive the cluster for a restore): a config file with the s3
// driver, no PVC, and the store's credentials from its Secret.
func TestRegistryImagesInObjectStore(t *testing.T) {
	objs := mustRender(t, "registry.dev.storage.objectStore=true")
	if find(objs, "PersistentVolumeClaim", "ployd-registry") != nil {
		t.Error("registry PVC rendered with images in the object store")
	}
	cm := find(objs, "ConfigMap", "ployd-registry")
	if cm == nil {
		t.Fatal("no registry config")
	}
	data, _ := get(cm, "data").(map[string]any)
	cfg, _ := data["config.yml"].(string)
	for _, want := range []string{"s3:", "regionendpoint: \"http://seaweedfs.seaweedfs.svc:8333\"", "bucket: \"ployd\"",
		"rootdirectory: /registry", "disable: true"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("registry config lacks %q:\n%s", want, cfg)
		}
	}
	d := find(objs, "Deployment", "ployd-registry")
	expect(t, d, "spec.template.spec.containers[0].args[0]", "/etc/distribution/ployd/config.yml")
	expect(t, d, "spec.template.spec.containers[0].env[0].valueFrom.secretKeyRef.name", "ployd-s3")
	expect(t, d, "spec.template.spec.volumes[0].configMap.name", "ployd-registry")

	if find(mustRender(t), "PersistentVolumeClaim", "ployd-registry") == nil {
		t.Error("the default keeps images on a PVC")
	}
}

// profileFiles are the values files of an install profile as installed:
// small on kind as CI installs it, standard with its install-time values.
func profileFiles(profile string) ([]string, []string) {
	root := filepath.Join(chartDir(), "..", "..")
	if profile == "small" {
		return []string{filepath.Join(chartDir(), "values-small.yaml"), filepath.Join(root, "hack", "kind", "values-small-kind.yaml")}, nil
	}
	return []string{filepath.Join(chartDir(), "values-standard.yaml")},
		[]string{"storage.endpoint=https://s3.example.com", "gateway.acme.email=ops@example.com",
			"gateway.acme.cloudflareApiToken=token", "ployd.platformAdmins={ci@example.com}"}
}

// Acceptance (w6bak): backups are on by default in both install profiles:
// WAL archiving on the Cluster, a nightly ScheduledBackup with an
// immediate first backup, the archive under the bucket, the plugin's
// sidecar sized, PloydConfig saying so, and the preflight told to check
// for the plugin (with the right to list its Service).
func TestProfilesBackUpByDefault(t *testing.T) {
	for _, profile := range []string{"small", "standard"} {
		t.Run(profile, func(t *testing.T) {
			files, sets := profileFiles(profile)
			objs, errOut := renderWith(t, files, nil, sets...)
			if errOut != "" {
				t.Fatalf("helm template: %s", errOut)
			}
			cl := find(objs, "Cluster", "ployd-pg")
			expect(t, cl, "spec.plugins[0].name", "barman-cloud.cloudnative-pg.io")
			expect(t, cl, "spec.plugins[0].isWALArchiver", true)
			expect(t, cl, "spec.plugins[0].parameters.serverName", "ployd-pg")
			sb := find(objs, "ScheduledBackup", "ployd-pg-scheduled")
			expect(t, sb, "spec.schedule", "0 0 3 * * *")
			expect(t, sb, "spec.immediate", true)
			expect(t, sb, "spec.method", "plugin")
			st := find(objs, "ObjectStore", "ployd-pg-backup")
			expect(t, st, "spec.configuration.destinationPath", "s3://ployd/backups/postgres")
			expect(t, st, "spec.retentionPolicy", "30d")
			if get(st, "spec.instanceSidecarConfiguration.resources.requests.cpu") == nil ||
				get(st, "spec.instanceSidecarConfiguration.resources.limits.memory") == nil {
				t.Errorf("the plugin's sidecar is not sized: %v", get(st, "spec.instanceSidecarConfiguration"))
			}
			if profile == "small" {
				expect(t, st, "spec.configuration.s3Credentials.accessKeyId.name", "ployd-seaweedfs-s3")
				expect(t, st, "spec.configuration.endpointURL", "http://seaweedfs.seaweedfs.svc:8333")
			}
			expect(t, find(objs, "PloydConfig", "ployd"), "spec.backup.enabled", true)

			job := find(objs, "Job", "ployd-preflight")
			if args := fmt.Sprint(get(job, "spec.template.spec.containers[0].args")); !strings.Contains(args, "--backup=true") ||
				!strings.Contains(args, "--postgres-mode=cnpg") {
				t.Errorf("preflight args %s", args)
			}
			role := find(objs, "ClusterRole", "ployd-preflight-ployd-system")
			rules := fmt.Sprint(get(role, "rules"))
			if !strings.Contains(rules, "resources:[services] verbs:[list]") {
				t.Errorf("the preflight cannot list the plugin's Service: %s", rules)
			}
		})
	}
	// Turned off, nothing of it is rendered.
	files, sets := profileFiles("small")
	objs, errOut := renderWith(t, files, nil, append(sets, "backup.enabled=false")...)
	if errOut != "" {
		t.Fatal(errOut)
	}
	if find(objs, "ScheduledBackup", "ployd-pg-scheduled") != nil || find(objs, "ObjectStore", "ployd-pg-backup") != nil {
		t.Error("backup objects rendered with backup.enabled=false")
	}
	if get(find(objs, "Cluster", "ployd-pg"), "spec.plugins") != nil {
		t.Error("WAL archiving with backup.enabled=false")
	}
}

// Against a cluster that has CloudNativePG but not the barman-cloud
// plugin, the profile fails with a reason, not Helm's "no matches for
// kind ObjectStore"; with the plugin (or with backups off) it renders.
func TestProfileNeedsBarmanPlugin(t *testing.T) {
	files, sets := profileFiles("small")
	cnpgOnly := []string{"--api-versions", "postgresql.cnpg.io/v1"}
	_, errOut := renderWith(t, files, cnpgOnly, sets...)
	if !strings.Contains(errOut, "barman-cloud plugin") || !strings.Contains(errOut, "backup.enabled=false") {
		t.Errorf("without the plugin: %q", errOut)
	}
	if _, errOut := renderWith(t, files, append(cnpgOnly, "--api-versions", "barmancloud.cnpg.io/v1"), sets...); errOut != "" {
		t.Errorf("with the plugin: %s", errOut)
	}
	if _, errOut := renderWith(t, files, cnpgOnly, append(sets, "backup.enabled=false")...); errOut != "" {
		t.Errorf("backups off: %s", errOut)
	}
}
