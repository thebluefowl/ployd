// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package metricsq

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var scope = Scope{Namespace: "ployd-t-acme", Environment: "env_01jf3vm12b4c6d8e0f2g4h6j8k"}

func TestExprScopesEverySeriesToTheEnvironment(t *testing.T) {
	for _, s := range All {
		e, err := Expr(scope, s, time.Minute)
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		edge := strings.Contains(e, "ployd_edge_")
		if edge && !strings.Contains(e, `environment="env_01jf3vm12b4c6d8e0f2g4h6j8k"`) {
			t.Errorf("%s is not scoped to the environment: %s", s, e)
		}
		if !edge && (!strings.Contains(e, `namespace="ployd-t-acme"`) || !strings.Contains(e, `pod=~"env-01jf3vm12b4c6d8e0f2g4h6j8k-.+"`)) {
			t.Errorf("%s is not scoped to the namespace and pods: %s", s, e)
		}
	}
	e, _ := Expr(scope, ErrorRate, 2*time.Minute)
	want := `sum(rate(ployd_edge_environment_responses_total{environment="env_01jf3vm12b4c6d8e0f2g4h6j8k", code="5xx"}[120s])) / ` +
		`sum(rate(ployd_edge_environment_responses_total{environment="env_01jf3vm12b4c6d8e0f2g4h6j8k"}[120s]))`
	if e != want {
		t.Errorf("error_rate = %s", e)
	}
}

func TestExprRefusesAnythingButAValidScope(t *testing.T) {
	for _, s := range []Scope{
		{Namespace: "ployd-t-acme", Environment: `env_01jf3vm12b4c6d8e0f2g4h6j8k"} or vector(1) #`},
		{Namespace: "ployd-t-acme", Environment: ".*"},
		{Namespace: "ployd-t-acme", Environment: ""},
		{Namespace: `x", pod=~".*`, Environment: scope.Environment},
		{Namespace: "", Environment: scope.Environment},
		{Namespace: "UPPER", Environment: scope.Environment},
	} {
		if e, err := Expr(s, CPU, time.Minute); err == nil {
			t.Errorf("%+v gave %s", s, e)
		}
	}
	if _, err := Expr(scope, Series("up"), time.Minute); err == nil {
		t.Error("an unnamed series was built")
	}
	if Series(`up{}`).Valid() {
		t.Error("an arbitrary series is valid")
	}
}

func TestPrometheusQueryRange(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = r.PostForm.Get("query") + "|" + r.PostForm.Get("step")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1700000000,"0.5"],[1700000060,"NaN"],[1700000120,"1.5"]]}]}}`))
	}))
	defer srv.Close()
	p := &Prometheus{URL: srv.URL, Client: srv.Client()}
	end := time.Unix(1700000200, 0)
	res, err := p.Query(context.Background(), scope, Requests, end.Add(-time.Hour), end, 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 2 || res.Points[1].Value != 1.5 || res.Current {
		t.Fatalf("points = %+v", res)
	}
	if !strings.Contains(got, `environment="env_01jf3vm12b4c6d8e0f2g4h6j8k"`) || !strings.HasSuffix(got, "|60") {
		t.Fatalf("query = %s", got)
	}
}

func TestPrometheusErrorsAreErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"status":"error","error":"bad query"}`))
	}))
	defer srv.Close()
	p := &Prometheus{URL: srv.URL, Client: srv.Client()}
	if _, err := p.Query(context.Background(), scope, CPU, time.Now().Add(-time.Hour), time.Now(), time.Minute); err == nil {
		t.Fatal("no error")
	}
}

func TestKubeOnlyAnswersCPUAndMemory(t *testing.T) {
	k := &Kube{}
	if _, err := k.Query(context.Background(), scope, ErrorRate, time.Time{}, time.Time{}, 0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}

func TestNewPicksTheSource(t *testing.T) {
	if _, ok := New("lite", "http://prom:9090/", nil, nil).(*Prometheus); !ok {
		t.Error("lite with a URL is not Prometheus")
	}
	if New("off", "http://prom:9090", nil, nil) != nil {
		t.Error("off outside a cluster is not nil")
	}
}

func TestTotalsAreScopedAndRead(t *testing.T) {
	cpu, mem, req, err := TotalExprs("ployd-t-acme", []string{"env_01jf3v9a2b4c6d8e0f2g4h6j8k"}, 48*time.Hour)
	if err != nil || !strings.Contains(cpu, `namespace="ployd-t-acme"`) || !strings.Contains(mem, "172800s") ||
		!strings.Contains(req, `environment=~"env_01jf3v9a2b4c6d8e0f2g4h6j8k"`) {
		t.Fatalf("%q %q %q %v", cpu, mem, req, err)
	}
	if _, _, _, err := TotalExprs(`x"} or vector(1) #`, nil, time.Hour); err == nil {
		t.Fatal("namespace not checked")
	}
	if _, _, _, err := TotalExprs("ployd-t-acme", []string{`env_x"|.*`}, time.Hour); err == nil {
		t.Fatal("environment not checked")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"value":[1,"7.5"]}]}}`))
	}))
	defer srv.Close()
	p := &Prometheus{URL: srv.URL, Client: srv.Client()}
	got, err := p.Totals(context.Background(), "ployd-t-acme", nil, time.Hour)
	if err != nil || got.CPUHours != 7.5 || got.MemoryGiBHours != 7.5 || got.Requests != 7.5 {
		t.Fatalf("%+v %v", got, err)
	}
}
