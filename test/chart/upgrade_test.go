// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package chart

import "testing"

// WP-33: migrations run in a pre-upgrade hook Job (never on install, where
// Postgres does not exist yet); the edge rolls without losing capacity.
func TestMigrateHookJob(t *testing.T) {
	if find(mustRender(t), "Job", "ployd-migrate") != nil {
		t.Error("the migrate Job is rendered on install")
	}
	objs, errOut := renderWith(t, []string{chartDir() + "/values-kind.yaml"}, []string{"--is-upgrade"})
	if errOut != "" {
		t.Fatal(errOut)
	}
	job := find(objs, "Job", "ployd-migrate")
	if job == nil {
		t.Fatal("no migrate Job on upgrade")
	}
	ann, _ := get(job, "metadata.annotations").(map[string]any)
	for k, want := range map[string]string{
		"helm.sh/hook":               "pre-upgrade",
		"helm.sh/hook-weight":        "10",
		"helm.sh/hook-delete-policy": "before-hook-creation,hook-succeeded",
	} {
		if ann[k] != want {
			t.Errorf("annotation %s = %v, want %s", k, ann[k], want)
		}
	}
	expect(t, job, "spec.template.spec.containers[0].args[0]", "--migrate")
	expect(t, job, "spec.template.spec.restartPolicy", "Never")

	objs, errOut = renderWith(t, []string{chartDir() + "/values-kind.yaml"}, []string{"--is-upgrade"}, "migrate.enabled=false")
	if errOut != "" || find(objs, "Job", "ployd-migrate") != nil {
		t.Errorf("migrate.enabled=false still renders the Job (%s)", errOut)
	}
}

func TestEdgeRollsWithoutLosingCapacity(t *testing.T) {
	d := find(mustRender(t), "Deployment", "ployd-edge")
	expect(t, d, "spec.strategy.rollingUpdate.maxUnavailable", 0)
	expect(t, d, "spec.strategy.rollingUpdate.maxSurge", 1)
	expect(t, d, "spec.template.spec.containers[0].lifecycle.preStop.sleep.seconds", 10)
}
