// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package chart

import (
	"slices"
	"strings"
	"testing"
)

// WP-18: the PloydConfig carries the team quota and retention defaults,
// the operator may manage (and delete) team namespaces with their quota
// and LimitRange, and an empty platform admin list fails the install.

func TestPloydConfigTeamQuotaAndRetention(t *testing.T) {
	objs := mustRender(t)
	pc := find(objs, "PloydConfig", "ployd")
	expect(t, pc, "spec.teamQuota.cpu", "8")
	expect(t, pc, "spec.teamQuota.memory", "16Gi")
	expect(t, pc, "spec.teamQuota.pods", 100)
	expect(t, pc, "spec.teamQuota.defaultMemoryLimit", "512Mi")
	expect(t, pc, "spec.retention.logsDays", 14)
	expect(t, pc, "spec.retention.jobRunsDays", 30)

	objs = mustRender(t, "ployd.teamQuota.cpu=2", "ployd.teamQuota.storage=", "ployd.retention.jobRunsDays=7")
	pc = find(objs, "PloydConfig", "ployd")
	expect(t, pc, "spec.teamQuota.cpu", "2")
	if v := get(pc, "spec.teamQuota.storage"); v != nil {
		t.Errorf("an empty storage is rendered: %v", v)
	}
	expect(t, pc, "spec.retention.jobRunsDays", 7)
}

func TestOperatorManagesTeamNamespaces(t *testing.T) {
	objs := mustRender(t)
	var role object
	for _, o := range objs {
		if o["kind"] == "ClusterRole" && strings.HasSuffix(get(o, "metadata.name").(string), "-operator") {
			role = o
		}
	}
	if role == nil {
		t.Fatal("no operator ClusterRole")
	}
	verbs := map[string][]string{}
	for _, r := range get(role, "rules").([]any) {
		rule := r.(map[string]any)
		groups, _ := rule["apiGroups"].([]any)
		if len(groups) != 1 || groups[0] != "" {
			continue
		}
		for _, res := range rule["resources"].([]any) {
			for _, v := range rule["verbs"].([]any) {
				verbs[res.(string)] = append(verbs[res.(string)], v.(string))
			}
		}
	}
	for res, want := range map[string][]string{
		"namespaces":     {"get", "list", "watch", "create", "patch", "delete"},
		"resourcequotas": {"get", "list", "watch", "patch", "delete"},
		"limitranges":    {"get", "list", "watch", "patch", "delete"},
	} {
		for _, v := range want {
			if !slices.Contains(verbs[res], v) {
				t.Errorf("operator cannot %s %s (has %v)", v, res, verbs[res])
			}
		}
	}
}

func TestEmptyPlatformAdminsFailsInstall(t *testing.T) {
	_, errOut := render(t, "ployd.platformAdmins={}")
	if !strings.Contains(errOut, "platformAdmins must name at least one platform admin") {
		t.Fatalf("render without platform admins: %q", errOut)
	}
}
