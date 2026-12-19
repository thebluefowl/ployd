// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

// Package alerting is the alert side of observability (WP-20 b): the
// Prometheus rule file ployd-operator writes from the alert_rules table,
// the receiver Prometheus sends firing and resolved alerts to (it speaks
// the one Alertmanager endpoint Prometheus needs, so no Alertmanager runs),
// and the notification channels (email, Slack, webhook) it fans out to.
package alerting

import (
	"fmt"
	"strconv"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/metricsq"
)

// RuleLabel is the label that ties an alert Prometheus sends back to its
// alert_rules row.
const RuleLabel = "ployd_alert_rule"

// RuleWindow is the rate window of a rule's expression.
const RuleWindow = 2 * time.Minute

type ruleFile struct {
	Groups []ruleGroup `json:"groups"`
}

type ruleGroup struct {
	Name     string `json:"name"`
	Interval string `json:"interval"`
	Rules    []rule `json:"rules"`
}

type rule struct {
	Alert       string            `json:"alert"`
	Expr        string            `json:"expr"`
	For         string            `json:"for"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// Operators of a rule.
var promOp = map[string]string{"gt": ">", "lt": "<"}

// RuleExpr is the PromQL of one rule: its series, built by metricsq from the
// scope in the database, compared with the threshold.
func RuleExpr(r db.RuleWithNamespace) (string, error) {
	if r.EnvironmentID == nil || r.Threshold == nil || promOp[r.Op] == "" {
		return "", fmt.Errorf("alerting: rule %s is incomplete", r.ID)
	}
	series := metricsq.Series(r.Expression)
	if !series.Valid() {
		return "", fmt.Errorf("alerting: rule %s: unknown series %q", r.ID, r.Expression)
	}
	e, err := metricsq.Expr(metricsq.Scope{Namespace: r.Namespace, Environment: *r.EnvironmentID}, series, RuleWindow)
	if err != nil {
		return "", err
	}
	return "(" + e + ") " + promOp[r.Op] + " " + strconv.FormatFloat(*r.Threshold, 'g', -1, 64), nil
}

// RulesFile renders the Prometheus rule file for the enabled rules. A rule
// that cannot be rendered is left out and reported in skipped.
func RulesFile(rules []db.RuleWithNamespace) (file []byte, skipped []error, err error) {
	g := ruleGroup{Name: "ployd-alerts", Interval: "30s", Rules: []rule{}}
	for _, r := range rules {
		expr, err := RuleExpr(r)
		if err != nil {
			skipped = append(skipped, err)
			continue
		}
		g.Rules = append(g.Rules, rule{
			Alert: "PloydAlert", Expr: expr, For: fmt.Sprintf("%ds", r.ForSeconds),
			Labels:      map[string]string{RuleLabel: r.ID, "severity": r.Severity},
			Annotations: map[string]string{"value": "{{ $value }}"},
		})
	}
	file, err = yaml.Marshal(ruleFile{Groups: []ruleGroup{g}})
	return file, skipped, err
}

// OutboxKind is the outbox kind that asks ployd-operator to write the rule
// file again; OutboxObject is its (single) object.
const (
	OutboxKind   = "alert_rules"
	OutboxObject = "all"
)
