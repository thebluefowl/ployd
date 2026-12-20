// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package teamquota holds the limits of a team namespace (WP-18 d): the
// built-in defaults, the install defaults (PloydConfig spec.teamQuota, set
// from the chart's ployd.teamQuota and PATCH /install) and a team's own
// overrides (teams.quota, set with PUT /teams/{team}/quota), merged in that
// order. ployd-api validates and stores them; ployd-operator renders the
// result as the team namespace's ResourceQuota and LimitRange. It also
// holds the retention defaults (main.md "Observability").
package teamquota

import (
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"

	v1alpha1 "github.com/thebluefowl/ployd/api/v1alpha1"
)

// Builtin is the quota when neither the install nor the team names one:
// sized for a few server apps on the minimum cluster (main.md "Minimum
// cluster size").
var Builtin = v1alpha1.TeamQuotaSpec{
	CPU: "8", Memory: "16Gi", Storage: "50Gi", Pods: 100, MaxReplicas: 4,
	DefaultCPURequest: "100m", DefaultMemoryRequest: "256Mi", DefaultMemoryLimit: "512Mi",
}

// BuiltinRetention is the retention when the install names none: logs 14
// days, metrics 30 (main.md), build history 90 and job runs 30 (the job
// scheduler's DefaultHistoryDays).
var BuiltinRetention = v1alpha1.RetentionSpec{LogsDays: 14, MetricsDays: 30, BuildHistoryDays: 90, JobRunsDays: 30}

// Merge returns base with every field over sets replaced.
func Merge(base, over v1alpha1.TeamQuotaSpec) v1alpha1.TeamQuotaSpec {
	str := func(b, o string) string {
		if o != "" {
			return o
		}
		return b
	}
	num := func(b, o int32) int32 {
		if o > 0 {
			return o
		}
		return b
	}
	return v1alpha1.TeamQuotaSpec{
		CPU: str(base.CPU, over.CPU), Memory: str(base.Memory, over.Memory), Storage: str(base.Storage, over.Storage),
		Pods: num(base.Pods, over.Pods), MaxReplicas: num(base.MaxReplicas, over.MaxReplicas),
		BuildMinutes: num(base.BuildMinutes, over.BuildMinutes), ConcurrentBuilds: num(base.ConcurrentBuilds, over.ConcurrentBuilds),
		DefaultCPURequest:    str(base.DefaultCPURequest, over.DefaultCPURequest),
		DefaultMemoryRequest: str(base.DefaultMemoryRequest, over.DefaultMemoryRequest),
		DefaultMemoryLimit:   str(base.DefaultMemoryLimit, over.DefaultMemoryLimit),
	}
}

// Effective is a team's quota: Builtin, then the install default, then the
// team's overrides.
func Effective(install *v1alpha1.TeamQuotaSpec, team v1alpha1.TeamQuotaSpec) v1alpha1.TeamQuotaSpec {
	q := Builtin
	if install != nil {
		q = Merge(q, *install)
	}
	return Merge(q, team)
}

// MergeRetention returns base with every field over sets replaced.
func MergeRetention(base, over v1alpha1.RetentionSpec) v1alpha1.RetentionSpec {
	num := func(b, o int32) int32 {
		if o > 0 {
			return o
		}
		return b
	}
	return v1alpha1.RetentionSpec{
		LogsDays: num(base.LogsDays, over.LogsDays), MetricsDays: num(base.MetricsDays, over.MetricsDays),
		BuildHistoryDays: num(base.BuildHistoryDays, over.BuildHistoryDays), JobRunsDays: num(base.JobRunsDays, over.JobRunsDays),
	}
}

// EffectiveRetention is BuiltinRetention with the install's values on top.
func EffectiveRetention(install *v1alpha1.RetentionSpec) v1alpha1.RetentionSpec {
	if install == nil {
		return BuiltinRetention
	}
	return MergeRetention(BuiltinRetention, *install)
}

// Validate checks the quantities of q (empty fields are allowed) and that
// a container's default request fits its default limit.
func Validate(q v1alpha1.TeamQuotaSpec) error {
	var errs []error
	parsed := map[string]resource.Quantity{}
	for _, f := range []struct{ name, v string }{
		{"cpu", q.CPU}, {"memory", q.Memory}, {"storage", q.Storage}, {"defaultCpuRequest", q.DefaultCPURequest},
		{"defaultMemoryRequest", q.DefaultMemoryRequest}, {"defaultMemoryLimit", q.DefaultMemoryLimit},
	} {
		if f.v == "" {
			continue
		}
		v, err := resource.ParseQuantity(f.v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a Kubernetes quantity", f.name, f.v))
			continue
		}
		if v.Sign() <= 0 {
			errs = append(errs, fmt.Errorf("%s must be more than zero", f.name))
			continue
		}
		parsed[f.name] = v
	}
	if q.Pods < 0 || q.Pods > 10000 {
		errs = append(errs, errors.New("pods must be 1..10000"))
	}
	if q.BuildMinutes < 0 || q.ConcurrentBuilds < 0 || q.ConcurrentBuilds > 1000 {
		errs = append(errs, errors.New("buildMinutes must be 1.. and concurrentBuilds 1..1000"))
	}
	if q.MaxReplicas < 0 || q.MaxReplicas > 1000 {
		errs = append(errs, errors.New("maxReplicas must be 1..1000"))
	}
	req, okReq := parsed["defaultMemoryRequest"]
	lim, okLim := parsed["defaultMemoryLimit"]
	if okReq && okLim && req.Cmp(lim) > 0 {
		errs = append(errs, errors.New("defaultMemoryRequest is more than defaultMemoryLimit"))
	}
	return errors.Join(errs...)
}

// ValidateRetention checks every set field is 1..3650 days.
func ValidateRetention(r v1alpha1.RetentionSpec) error {
	for _, f := range []struct {
		name string
		v    int32
	}{{"logsDays", r.LogsDays}, {"metricsDays", r.MetricsDays}, {"buildHistoryDays", r.BuildHistoryDays}, {"jobRunsDays", r.JobRunsDays}} {
		if f.v < 0 || f.v > 3650 {
			return fmt.Errorf("%s must be 1..3650", f.name)
		}
	}
	return nil
}

// Keys of teams.quota (jsonb). maxReplicas predates this package (the
// operator's projectSelect reads it).
const (
	keyCPU, keyMemory, keyStorage, keyPods, keyMaxReplicas = "cpu", "memory", "storage", "pods", "maxReplicas"
	keyDefCPUReq, keyDefMemReq, keyDefMemLim               = "defaultCpuRequest", "defaultMemoryRequest", "defaultMemoryLimit"
	keyBuildMinutes, keyConcurrentBuilds                   = "buildMinutes", "concurrentBuilds"
)

// FromMap reads teams.quota; unknown keys and wrong types are ignored.
func FromMap(m map[string]any) v1alpha1.TeamQuotaSpec {
	s := func(k string) string {
		v, _ := m[k].(string)
		return v
	}
	n := func(k string) int32 {
		switch v := m[k].(type) {
		case float64:
			if v > 0 && v <= 1<<30 {
				return int32(v)
			}
		case int:
			if v > 0 && v <= 1<<30 {
				return int32(v) //nolint:gosec // bounded above
			}
		case int32:
			return v
		case int64:
			if v > 0 && v <= 1<<30 {
				return int32(v) //nolint:gosec // bounded above
			}
		}
		return 0
	}
	return v1alpha1.TeamQuotaSpec{
		CPU: s(keyCPU), Memory: s(keyMemory), Storage: s(keyStorage), Pods: n(keyPods), MaxReplicas: n(keyMaxReplicas),
		BuildMinutes: n(keyBuildMinutes), ConcurrentBuilds: n(keyConcurrentBuilds),
		DefaultCPURequest: s(keyDefCPUReq), DefaultMemoryRequest: s(keyDefMemReq), DefaultMemoryLimit: s(keyDefMemLim),
	}
}

// ToMap is teams.quota for q: only the fields it sets.
func ToMap(q v1alpha1.TeamQuotaSpec) map[string]any {
	m := map[string]any{}
	for k, v := range map[string]string{keyCPU: q.CPU, keyMemory: q.Memory, keyStorage: q.Storage,
		keyDefCPUReq: q.DefaultCPURequest, keyDefMemReq: q.DefaultMemoryRequest, keyDefMemLim: q.DefaultMemoryLimit} {
		if v != "" {
			m[k] = v
		}
	}
	if q.Pods > 0 {
		m[keyPods] = q.Pods
	}
	if q.MaxReplicas > 0 {
		m[keyMaxReplicas] = q.MaxReplicas
	}
	if q.BuildMinutes > 0 {
		m[keyBuildMinutes] = q.BuildMinutes
	}
	if q.ConcurrentBuilds > 0 {
		m[keyConcurrentBuilds] = q.ConcurrentBuilds
	}
	return m
}
