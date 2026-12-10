// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package footprint

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// The repository's root, from this package's directory.
const root = "../.."

// ProfileFootprint is the idle footprint a profile declares: the chart
// rendered with charts/ployd/values-<profile>.yaml (helm template) plus
// the prerequisites in hack/prereqs/<profile>.env. When postgres.mode is
// cnpg and the chart renders no CloudNativePG Cluster, the profile's
// postgres.cnpg sizing stands in for it.
func ProfileFootprint(ctx context.Context, helm, profile string, nodes int64, set ...string) (Footprint, error) {
	chart := filepath.Join(root, "charts", "ployd")
	valuesFile := filepath.Join(chart, "values-"+profile+".yaml")
	args := []string{"template", "ployd", chart, "-n", "ployd-system", "--kube-version", "1.34.0",
		"-f", valuesFile, "--set", "ployd.platformAdmins={ci@example.com}"}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	cmd := exec.CommandContext(ctx, helm, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return Footprint{}, &helmError{err: err, stderr: errb.String()}
	}
	chartFP, err := Rendered(&out, nodes)
	if err != nil {
		return Footprint{}, err
	}
	if err := addCNPGPlaceholder(&chartFP, valuesFile); err != nil {
		return Footprint{}, err
	}
	env, err := Env(filepath.Join(root, "hack", "prereqs", profile+".env"))
	if err != nil {
		return Footprint{}, err
	}
	pre, err := Prereqs(env)
	if err != nil {
		return Footprint{}, err
	}
	return Merge(chartFP, pre), nil
}

type helmError struct {
	err    error
	stderr string
}

func (e *helmError) Error() string { return "helm template: " + e.err.Error() + "\n" + e.stderr }

func addCNPGPlaceholder(f *Footprint, valuesFile string) error {
	for _, c := range f.Components {
		if strings.Contains(c.Name, "/cluster/") {
			return nil
		}
	}
	b, err := os.ReadFile(valuesFile)
	if err != nil {
		return err
	}
	var v struct {
		Postgres struct {
			Mode string `json:"mode"`
			CNPG struct {
				Instances int64                       `json:"instances"`
				Resources corev1.ResourceRequirements `json:"resources"`
			} `json:"cnpg"`
		} `json:"postgres"`
	}
	if err := yaml.Unmarshal(b, &v); err != nil {
		return err
	}
	if v.Postgres.Mode != "cnpg" {
		return nil
	}
	n := max(v.Postgres.CNPG.Instances, 1)
	merged := Merge(*f, Footprint{Components: []Component{{
		Name:     "ployd-system/cluster/ployd-pg (postgres.cnpg sizing)",
		Replicas: n,
		Requests: fromList(v.Postgres.CNPG.Resources.Requests).Times(n),
	}}})
	*f = merged
	return nil
}

func helmPath(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("PLOYD_REQUIRE_HELM") == "1" {
			t.Fatal("helm is not installed (PLOYD_REQUIRE_HELM=1)")
		}
		t.Skip("helm is not installed; set PLOYD_REQUIRE_HELM=1 to make this an error")
	}
	return p
}

// Acceptance (WP-10): the small profile's idle requests stay within the
// documented floor, and CI fails when they grow by more than the baseline's
// tolerance (10%) over the committed baseline. UPDATE_FOOTPRINT=1 rewrites
// the baseline (make footprint-baseline).
func TestSmallProfileFootprint(t *testing.T) {
	helm := helmPath(t)
	path := filepath.Join(root, "charts", "ployd", "footprint", "small.json")
	base, err := ReadBaseline(path)
	if err != nil {
		t.Fatalf("reading the baseline: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	got, err := ProfileFootprint(ctx, helm, "small", base.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("small profile, idle requests:\n%s", Table(got))

	if over := got.Total.Within(base.Floor, 0); len(over) > 0 {
		t.Errorf("the small profile is over the documented floor (%v): %s", base.Floor, strings.Join(over, ", "))
	}
	if os.Getenv("UPDATE_FOOTPRINT") == "1" {
		base.Footprint = got
		if err := WriteBaseline(path, base); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", path)
		return
	}
	if over := got.Total.Within(base.Total, base.Tolerance); len(over) > 0 {
		t.Errorf("the small profile's idle requests grew more than %.0f%% over the baseline %s (%s): %s\n"+
			"If the growth is intended, run make footprint-baseline, keep it within the floor and commit the file.",
			base.Tolerance*100, path, base.Total, strings.Join(over, ", "))
	}
}

// The standard profile renders with its install-time values and its total
// is logged; it has no floor of its own (about twice small).
func TestStandardProfileRenders(t *testing.T) {
	helm := helmPath(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	got, err := ProfileFootprint(ctx, helm, "standard", 3,
		"storage.endpoint=https://s3.example.com", "gateway.acme.email=ops@example.com",
		"gateway.acme.cloudflareApiToken=token")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("standard profile, idle requests:\n%s", Table(got))
	small, err := ProfileFootprint(ctx, helm, "small", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got.Total.CPUMilli <= small.Total.CPUMilli || got.Total.MemoryMi <= small.Total.MemoryMi {
		t.Errorf("standard (%v) should request more than small (%v)", got.Total, small.Total)
	}
	// Without the install-time values the chart refuses to render.
	if _, err := ProfileFootprint(ctx, helm, "standard", 3); err == nil || !strings.Contains(err.Error(), "storage.endpoint") {
		t.Errorf("standard without storage.endpoint: %v", err)
	}
}
