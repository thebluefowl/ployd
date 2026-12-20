// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package edgeproxy

import (
	"strings"
	"testing"
)

func TestInjectionPoints(t *testing.T) {
	for in, want := range map[string]string{
		"<html><head><title>x</title></head></html>": "<html><head>" + envTag + "<title>x</title></head></html>",
		"<HEAD lang=en><x>":                          "<HEAD lang=en>" + envTag + "<x>",
		"<header></header><script src=a.js>":         "<header></header>" + envTag + "<script src=a.js>",
		"hi":                                         envTag + "hi",
		"İ<head>":                                    "İ<head>" + envTag, // non-ASCII must not shift offsets
	} {
		mustEq(t, in, string(injectEnv([]byte(in))), want)
	}
}

func TestLocationsStayLocal(t *testing.T) {
	for in, want := range map[string]string{
		"/\t/evil.com":         "/evil.com",
		"//evil.com":           "/evil.com",
		`/\evil.com`:           "/evil.com",
		"/a/b?x=//y":           "/a/b?x=//y",
		"https://ok.example/x": "https://ok.example/x",
	} {
		mustEq(t, in, localLocation(in), want)
	}
}

func TestHashedNames(t *testing.T) {
	for p, want := range map[string]bool{
		"/assets/anything.js": true, "/_next/static/chunks/a.js": true, "/static/main.3f9a1c7e.js": true,
		"/x/index-DiewCmv4.css": true, "/secret.pdf": false, "/config.json": false, "/robots.txt": false,
	} {
		mustEq(t, p, isHashed(p), want)
	}
}

func TestEnvJSEscapes(t *testing.T) {
	js := envJS(map[string]string{"A": "</script><b>"})
	if strings.Contains(js, "</script>") {
		t.Error("env.js can close a script element")
	}
	if !strings.HasPrefix(js, `window.__PLOYD_ENV__ = Object.freeze({"A"`) {
		t.Errorf("env.js = %q", js)
	}
}

func TestMetricsCountResponses(t *testing.T) {
	m := NewMetrics()
	m.observe(200, 0.002)
	m.observe(404, 1.0)
	fams, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]float64{}
	for _, f := range fams {
		for _, mt := range f.GetMetric() {
			switch f.GetName() {
			case "ployd_edge_responses_total":
				counts[mt.GetLabel()[0].GetValue()] = mt.GetCounter().GetValue()
			case "ployd_edge_request_duration_seconds":
				counts["observed"] = float64(mt.GetHistogram().GetSampleCount())
			}
		}
	}
	mustEq(t, "2xx", counts["2xx"], 1)
	mustEq(t, "4xx", counts["4xx"], 1)
	mustEq(t, "observed", counts["observed"], 2)
}

func TestMetricsCountResponsesPerEnvironment(t *testing.T) {
	m := NewMetrics()
	m.observeEnv("env_a", 200, 0.01)
	m.observeEnv("env_a", 503, 0.2)
	m.observeEnv("", 500, 0.2) // no environment: not counted
	got := map[string]float64{}
	fams, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() != "ployd_edge_environment_responses_total" {
			continue
		}
		for _, mt := range f.GetMetric() {
			got[mt.GetLabel()[1].GetValue()+"/"+mt.GetLabel()[0].GetValue()] = mt.GetCounter().GetValue()
		}
	}
	if len(got) != 2 || got["env_a/2xx"] != 1 || got["env_a/5xx"] != 1 {
		t.Fatalf("per-environment responses = %v", got)
	}
}
