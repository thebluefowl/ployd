// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
	"github.com/thebluefowl/ployd/internal/operator/workload"
)

func TestTeamObjects(t *testing.T) {
	team := TeamRow{ID: "team_x", Slug: "x", Namespace: "ployd-t-x", Quota: map[string]any{"pods": float64(5)}}
	objs := TeamObjects(team, &v1alpha1.TeamQuotaSpec{Memory: "3Gi"}, &workload.NetworkRules{})
	if len(objs) != 5 {
		t.Fatalf("%d objects", len(objs))
	}
	ns := objs[0].(*corev1.Namespace)
	if ns.Name != "ployd-t-x" || ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" ||
		ns.Labels[v1alpha1.LabelTeam] != "team_x" {
		t.Fatalf("namespace %+v", ns.ObjectMeta)
	}
	q := objs[1].(*corev1.ResourceQuota)
	if q.Spec.Hard.Pods().Value() != 5 || q.Spec.Hard.Name(corev1.ResourceLimitsMemory, "").String() != "3Gi" ||
		q.Spec.Hard.Name(corev1.ResourceRequestsCPU, "").String() != "8" {
		t.Fatalf("quota %v", q.Spec.Hard)
	}
	for _, o := range objs[1:] {
		if o.GetNamespace() != "ployd-t-x" || o.GetLabels()[v1alpha1.LabelTeam] != "team_x" {
			t.Fatalf("%T %s/%s %v", o, o.GetNamespace(), o.GetName(), o.GetLabels())
		}
	}
	if _, ok := objs[4].(*networkingv1.NetworkPolicy); !ok {
		t.Fatalf("%T", objs[4])
	}
	if n := len(TeamObjects(team, nil, nil)); n != 3 {
		t.Fatalf("without network rules: %d objects", n)
	}
}
