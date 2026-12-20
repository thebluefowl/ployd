// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package metricsq

import (
	"context"
	"encoding/json"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes"

	"github.com/thebluefowl/ployd/api/v1alpha1"
)

// Kube reads the pods' current usage from metrics-server (observability
// off): cpu and memory, one point, no history.
type Kube struct {
	Client kubernetes.Interface
	Now    func() time.Time
}

// Query implements Source; start, end and step are ignored.
func (k *Kube) Query(ctx context.Context, s Scope, series Series, _, _ time.Time, _ time.Duration) (Result, error) {
	if series != CPU && series != Memory {
		return Result{}, ErrUnsupported
	}
	if _, err := Expr(s, series, time.Minute); err != nil { // validates the scope
		return Result{}, err
	}
	raw, err := k.Client.CoreV1().RESTClient().Get().
		AbsPath("/apis/metrics.k8s.io/v1beta1/namespaces/"+s.Namespace+"/pods").
		Param("labelSelector", v1alpha1.LabelEnvironment+"="+s.Environment).DoRaw(ctx)
	if err != nil {
		return Result{}, err
	}
	var list struct {
		Items []struct {
			Containers []struct {
				Usage map[string]string `json:"usage"`
			} `json:"containers"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return Result{}, err
	}
	key := "cpu"
	if series == Memory {
		key = "memory"
	}
	var total float64
	for _, p := range list.Items {
		for _, c := range p.Containers {
			if q, err := resource.ParseQuantity(c.Usage[key]); err == nil {
				total += q.AsApproximateFloat64()
			}
		}
	}
	now := time.Now
	if k.Now != nil {
		now = k.Now
	}
	return Result{Current: true, Points: []Point{{At: now().UTC(), Value: total}}}, nil
}
