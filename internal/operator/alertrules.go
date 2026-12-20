// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package operator

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thebluefowl/ployd/internal/alerting"
)

// Alert rules (WP-20 b). The bundled Prometheus (hack/prereqs/observability.yaml)
// is a plain Prometheus, not the Prometheus Operator, so there is no
// PrometheusRule CRD to project into: the rule file is a ConfigMap in the
// observability namespace that Prometheus mounts (optional) and reads with
// rule_files. A cluster with the Prometheus Operator can run Prometheus
// against the same ConfigMap or copy it into a PrometheusRule.
const (
	// AlertRulesConfigMap is the ConfigMap, and AlertRulesKey the file in it.
	AlertRulesConfigMap = "ployd-alert-rules"
	AlertRulesKey       = "rules.yml"
)

// AlertRulesConfig configures the rule file. An empty Namespace turns it off
// (observability off or external without one).
type AlertRulesConfig struct {
	Namespace string
	// PrometheusURL, when set, is asked to reload its rules after a change
	// (the bundled Prometheus runs with --web.enable-lifecycle).
	PrometheusURL string
}

// ApplyAlertRules writes the rule file from every enabled rule in Postgres.
func (p *Projector) ApplyAlertRules(ctx context.Context) error {
	if p.AlertRules.Namespace == "" {
		return nil
	}
	rules, err := p.Store.DB.Alerts.EnabledRules(ctx)
	if err != nil {
		return err
	}
	// A rule that cannot be rendered (an unknown series) is left out: the
	// API checks them when they are saved.
	file, _, err := alerting.RulesFile(rules)
	if err != nil {
		return err
	}
	live := &unstructured.Unstructured{}
	live.SetAPIVersion("v1")
	live.SetKind("ConfigMap")
	switch err := p.Client.Get(ctx, client.ObjectKey{Namespace: p.AlertRules.Namespace, Name: AlertRulesConfigMap}, live); {
	case err == nil:
		if data, _, _ := unstructured.NestedStringMap(live.Object, "data"); data[AlertRulesKey] == string(file) {
			return nil
		}
	case !apierrors.IsNotFound(err):
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.AlertRules.Namespace, Name: AlertRulesConfigMap,
			Labels: labels("", "", "", "")},
		Data: map[string]string{AlertRulesKey: string(file)},
	}
	if err := p.apply(ctx, cm, nil); err != nil {
		return err
	}
	reloadPrometheus(p.AlertRules.PrometheusURL)
	return nil
}

var (
	reloading   atomic.Bool
	reloadUntil atomic.Int64 // unix nanoseconds
)

// reloadPrometheus asks Prometheus to re-read its rule files every 30 s for
// the next 4 minutes: the kubelet takes up to about 2 minutes to show a
// changed ConfigMap in the pod, and Prometheus has no file watch of its own.
// A change while a run is going extends it.
func reloadPrometheus(url string) {
	if url == "" {
		return
	}
	reloadUntil.Store(time.Now().Add(4 * time.Minute).UnixNano())
	if !reloading.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer reloading.Store(false)
		hc := &http.Client{Timeout: 10 * time.Second}
		for time.Now().UnixNano() < reloadUntil.Load() {
			time.Sleep(30 * time.Second)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url+"/-/reload", nil)
			if err != nil {
				return
			}
			if resp, err := hc.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
	}()
}
