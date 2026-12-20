// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build envtest

package operator_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/thebluefowl/ployd/internal/alerting"
	"github.com/thebluefowl/ployd/internal/db"
	"github.com/thebluefowl/ployd/internal/operator"
)

// WP-20 b: an alert rule row is projected into the rule file ConfigMap
// (outbox kind alert_rules), scoped to its environment; disabling it takes
// it out again.
func TestAlertRulesAreProjectedIntoTheRuleFile(t *testing.T) {
	ctx := context.Background()
	s := seedProject(t, "alerts")
	threshold := 0.05
	var rule db.AlertRule
	err := store.WithTx(ctx, func(r *db.Repos) error {
		var err error
		rule, err = r.Alerts.CreateRule(ctx, db.AlertRule{TeamID: s.team.ID, ProjectID: &s.prj.ID, EnvironmentID: &s.env.ID,
			Name: "5xx", Expression: "error_rate", Threshold: &threshold, ForSeconds: 60, Severity: "critical", Enabled: true})
		if err != nil {
			return err
		}
		_, err = r.Outbox.Enqueue(ctx, alerting.OutboxKind, alerting.OutboxObject)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	rules := func() (string, error) {
		var cm corev1.ConfigMap
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: systemNS, Name: operator.AlertRulesConfigMap}, &cm); err != nil {
			return "", err
		}
		return cm.Data[operator.AlertRulesKey], nil
	}
	eventually(t, "the rule file with the rule", func() error {
		file, err := rules()
		if err != nil {
			return err
		}
		var f struct {
			Groups []struct {
				Rules []struct {
					Expr   string
					Labels map[string]string
				}
			}
		}
		if err := yaml.Unmarshal([]byte(file), &f); err != nil {
			return err
		}
		for _, g := range f.Groups {
			for _, r := range g.Rules {
				if r.Labels[alerting.RuleLabel] == rule.ID && strings.Contains(r.Expr, `environment="`+s.env.ID+`"`) &&
					strings.HasSuffix(r.Expr, "> 0.05") {
					return nil
				}
			}
		}
		return fmt.Errorf("no rule for %s in %s", rule.ID, file)
	})

	rule.Enabled = false
	err = store.WithTx(ctx, func(r *db.Repos) error {
		if _, err := r.Alerts.UpdateRule(ctx, rule); err != nil {
			return err
		}
		_, err := r.Outbox.Enqueue(ctx, alerting.OutboxKind, alerting.OutboxObject)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the rule file without the rule", func() error {
		file, err := rules()
		if err != nil {
			return err
		}
		if strings.Contains(file, rule.ID) {
			return fmt.Errorf("still there: %s", file)
		}
		return nil
	})
}
