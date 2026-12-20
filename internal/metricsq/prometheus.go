// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package metricsq

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Prometheus reads series from a Prometheus HTTP API.
type Prometheus struct {
	URL    string // no trailing slash
	Client *http.Client
}

// Query implements Source with query_range.
func (p *Prometheus) Query(ctx context.Context, s Scope, series Series, start, end time.Time, step time.Duration) (Result, error) {
	expr, err := Expr(s, series, max(step, time.Minute))
	if err != nil {
		return Result{}, err
	}
	v := url.Values{"query": {expr}, "start": {ts(start)}, "end": {ts(end)}, "step": {strconv.Itoa(int(step / time.Second))}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/api/v1/query_range", strings.NewReader(v.Encode()))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.Client.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return Result{}, err
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Values [][2]any `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || resp.StatusCode != http.StatusOK || out.Status != "success" {
		return Result{}, fmt.Errorf("prometheus: %d %s", resp.StatusCode, out.Error)
	}
	var res Result
	for _, r := range out.Data.Result {
		for _, pair := range r.Values {
			t, ok1 := pair[0].(float64)
			sv, ok2 := pair[1].(string)
			f, err := strconv.ParseFloat(sv, 64)
			// NaN is "no traffic" for a ratio or a quantile: leave it out.
			if !ok1 || !ok2 || err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			res.Points = append(res.Points, Point{At: time.Unix(int64(t), 0).UTC(), Value: f})
		}
		break // the expressions aggregate to one series
	}
	return res, nil
}

func ts(t time.Time) string { return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', 3, 64) }

// Totals implements Totaler with instant queries at the current time.
func (p *Prometheus) Totals(ctx context.Context, namespace string, envs []string, window time.Duration) (Totals, error) {
	cpu, mem, req, err := TotalExprs(namespace, envs, window)
	if err != nil {
		return Totals{}, err
	}
	var t Totals
	for expr, dst := range map[string]*float64{cpu: &t.CPUHours, mem: &t.MemoryGiBHours, req: &t.Requests} {
		if *dst, err = p.scalar(ctx, expr); err != nil {
			return Totals{}, err
		}
	}
	return t, nil
}

// scalar runs an instant query and returns its first sample (0 when empty).
func (p *Prometheus) scalar(ctx context.Context, expr string) (float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/api/v1/query", strings.NewReader(url.Values{"query": {expr}}.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || resp.StatusCode != http.StatusOK || out.Status != "success" {
		return 0, fmt.Errorf("prometheus: %d %s", resp.StatusCode, out.Error)
	}
	if len(out.Data.Result) == 0 {
		return 0, nil
	}
	sv, _ := out.Data.Result[0].Value[1].(string)
	f, err := strconv.ParseFloat(sv, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, nil
	}
	return f, nil
}
