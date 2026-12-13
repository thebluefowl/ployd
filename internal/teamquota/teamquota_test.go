// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package teamquota

import (
	"encoding/json"
	"testing"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

func TestEffectiveLayersBuiltinInstallTeam(t *testing.T) {
	got := Effective(&v1alpha1.TeamQuotaSpec{CPU: "4", Pods: 20}, v1alpha1.TeamQuotaSpec{CPU: "2", Memory: "1Gi"})
	want := Builtin
	want.CPU, want.Memory, want.Pods = "2", "1Gi", 20
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if Effective(nil, v1alpha1.TeamQuotaSpec{}) != Builtin {
		t.Fatal("no settings is the built-in quota")
	}
	r := EffectiveRetention(&v1alpha1.RetentionSpec{LogsDays: 3})
	if r.LogsDays != 3 || r.MetricsDays != 30 || r.JobRunsDays != 30 || EffectiveRetention(nil) != BuiltinRetention {
		t.Fatalf("retention %+v", r)
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(Builtin); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []v1alpha1.TeamQuotaSpec{
		{CPU: "x"}, {Memory: "0"}, {Storage: "-5Gi"}, {Pods: -1}, {Pods: 10001}, {MaxReplicas: 1001},
		{DefaultMemoryRequest: "2Gi", DefaultMemoryLimit: "1Gi"},
	} {
		if Validate(bad) == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if ValidateRetention(v1alpha1.RetentionSpec{JobRunsDays: 4000}) == nil || ValidateRetention(BuiltinRetention) != nil {
		t.Fatal("retention bounds")
	}
}

// teams.quota round-trips through JSON (how Postgres returns it), and the
// operator's older maxReplicas key keeps its meaning.
func TestMapRoundTrip(t *testing.T) {
	q := v1alpha1.TeamQuotaSpec{CPU: "1", Memory: "2Gi", Pods: 9, MaxReplicas: 3, DefaultCPURequest: "10m"}
	b, _ := json.Marshal(ToMap(q))
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if got := FromMap(m); got != q {
		t.Fatalf("got %+v want %+v", got, q)
	}
	if m["maxReplicas"] != float64(3) {
		t.Fatalf("maxReplicas key: %v", m)
	}
	if FromMap(map[string]any{"pods": "many", "cpu": 3.0}) != (v1alpha1.TeamQuotaSpec{}) {
		t.Fatal("wrong types are ignored")
	}
}
