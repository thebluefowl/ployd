// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Operator metrics, served with controller-runtime's on the metrics
// endpoint.
var (
	outboxAppliedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ployd_operator_outbox_applied_total",
		Help: "Outbox rows projected into CRs, by kind and result (ok, error, dropped).",
	}, []string{"kind", "result"})
	deploysTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "ployd_operator_deploys_total",
		Help: "Pointer swaps recorded (deploy.succeeded events written).",
	})
	deployFailuresTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "ployd_operator_deploy_failures_total",
		Help: "Rollouts that could not finish (deploy.failed events written).",
	})
	releasesPrunedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "ployd_operator_releases_pruned_total",
		Help: "Release CRs removed by garbage collection.",
	})
	resyncsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ployd_operator_resyncs_total",
		Help: "Full Postgres-to-CR resyncs, by result.",
	}, []string{"result"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(outboxAppliedTotal, deploysTotal, deployFailuresTotal, releasesPrunedTotal, resyncsTotal)
}
