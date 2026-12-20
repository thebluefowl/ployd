// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package runtimelogs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/thebluefowl/ployd/internal/obsauth"
	"github.com/thebluefowl/ployd/internal/runtimelogs"
)

var scope = runtimelogs.Scope{Namespace: "ployd-t-acme", Team: "team_1", Project: "prj_1", Environment: "env_1"}

func stream(pod, io string, vals ...[2]string) map[string]any {
	v := [][]string{}
	for _, x := range vals {
		v = append(v, []string{x[0], x[1]})
	}
	return map[string]any{"stream": map[string]string{"ployd_team": "team_1", "k8s_pod_name": pod, "log_iostream": io}, "values": v}
}

func TestLokiQuery(t *testing.T) {
	var got http.Request
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = *r
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"result": []any{
			stream("web-a", "stdout", [2]string{"1000000002", "two"}, [2]string{"1000000001", "one"}),
			stream("web-b", "stderr", [2]string{"1000000003", "three"}),
		}}})
	}))
	defer loki.Close()
	src := runtimelogs.New("lite", loki.URL+"/", nil, nil)
	end := time.Unix(0, 2_000_000_000)
	lines, more, err := src.Query(context.Background(), scope, runtimelogs.Params{
		Start: time.Unix(0, 1), End: end, Limit: 3, Contains: "err"})
	if err != nil {
		t.Fatal(err)
	}
	q := got.URL.Query()
	want := `{ployd_team="team_1",ployd_project="prj_1",ployd_environment="env_1"} |= "err"`
	if got.URL.Path != "/loki/api/v1/query_range" || q.Get("query") != want || q.Get("direction") != "backward" ||
		q.Get("limit") != "3" || q.Get("end") != "2000000000" {
		t.Fatalf("request %s?%s", got.URL.Path, got.URL.RawQuery)
	}
	if !more || len(lines) != 3 || lines[0].Text != "three" || lines[0].Pod != "web-b" || lines[0].Stream != "stderr" ||
		lines[2].Text != "one" {
		t.Fatalf("lines %+v more=%v", lines, more)
	}
}

// A caller controls only the text of a line filter, which is quoted: it can
// never add or change a selector or a pipeline stage.
func TestLokiQueryTextCannotInjectLogQL(t *testing.T) {
	var query string
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query().Get("query")
		_, _ = w.Write([]byte(`{"data":{"result":[]}}`))
	}))
	defer loki.Close()
	src := runtimelogs.New("lite", loki.URL, nil, nil)
	evil := `x" or {ployd_team=~".+"} |= "`
	if _, _, err := src.Query(context.Background(), scope, runtimelogs.Params{Limit: 1, Contains: evil}); err != nil {
		t.Fatal(err)
	}
	prefix := `{ployd_team="team_1",ployd_project="prj_1",ployd_environment="env_1"} |= `
	if !strings.HasPrefix(query, prefix) || strings.Count(query, "{") != 1+strings.Count(evil, "{") {
		t.Fatalf("query %s", query)
	}
	// What follows the filter operator is one Go-quoted string literal.
	var lit string
	if _, err := fmt.Sscanf(strings.TrimPrefix(query, prefix), "%q", &lit); err != nil || lit != evil {
		t.Fatalf("filter %q (%v): not the quoted text", lit, err)
	}
	// Label values are quoted too.
	hostile := scope
	hostile.Team = `a"} or {x="`
	if _, _, err := src.Query(context.Background(), hostile, runtimelogs.Params{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(query, `{ployd_team="a\"} or {x=\"",`) {
		t.Fatalf("query %s", query)
	}
}

func TestLokiQueryError(t *testing.T) {
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "too many outstanding requests", http.StatusTooManyRequests)
	}))
	defer loki.Close()
	_, _, err := runtimelogs.New("full", loki.URL, nil, nil).Query(context.Background(), scope, runtimelogs.Params{Limit: 1})
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err %v", err)
	}
}

func TestLokiTail(t *testing.T) {
	var query, start string
	mux := http.NewServeMux()
	mux.Handle("/loki/api/v1/tail", websocket.Handler(func(c *websocket.Conn) {
		query, start = c.Request().URL.Query().Get("query"), c.Request().URL.Query().Get("start")
		_ = websocket.JSON.Send(c, map[string]any{"streams": []any{
			stream("web-a", "stdout", [2]string{"1000000002", "two"}, [2]string{"1000000001", "one"})}})
		time.Sleep(5 * time.Second) // held open until the client leaves
	}))
	loki := httptest.NewServer(mux)
	defer loki.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got []string
	err := runtimelogs.New("lite", loki.URL, nil, nil).Tail(ctx, scope, time.Unix(0, 5), "", func(l runtimelogs.Line) error {
		got = append(got, l.Text)
		if len(got) == 2 {
			cancel()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "one,two" || start != "5" ||
		query != `{ployd_team="team_1",ployd_project="prj_1",ployd_environment="env_1"}` {
		t.Fatalf("got %v start %s query %s", got, start, query)
	}
}

// fakeKube is a Kubernetes API with one pod per name in pods, listed only
// for the scope's label selector; each pod's log is its name's lines.
func fakeKube(t *testing.T, selector *string) kubernetes.Interface {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/ployd-t-acme/pods", func(w http.ResponseWriter, r *http.Request) {
		*selector = r.URL.Query().Get("labelSelector")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"},
			Items: []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Name: "web-a"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
					Status: corev1.PodStatus{Phase: corev1.PodRunning}},
				{ObjectMeta: metav1.ObjectMeta{Name: "web-b"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
					Status: corev1.PodStatus{Phase: corev1.PodRunning}},
				{ObjectMeta: metav1.ObjectMeta{Name: "web-c"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
					Status: corev1.PodStatus{Phase: corev1.PodPending}},
			}})
	})
	mux.HandleFunc("/api/v1/namespaces/ployd-t-acme/pods/web-a/log", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("timestamps") != "true" {
			t.Errorf("no timestamps: %s", r.URL.RawQuery)
		}
		_, _ = fmt.Fprint(w, "2026-01-01T00:00:01.000000001Z hello\n2026-01-01T00:00:03Z boom\n")
	})
	mux.HandleFunc("/api/v1/namespaces/ployd-t-acme/pods/web-b/log", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "2026-01-01T00:00:02Z world\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	kube, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return kube
}

func TestKubeQueryOff(t *testing.T) {
	var selector string
	src := runtimelogs.New("off", "http://loki.invalid:3100", fakeKube(t, &selector), nil)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lines, more, err := src.Query(context.Background(), scope, runtimelogs.Params{
		Start: start, End: start.Add(time.Minute), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	// Scoped by every Ployd label, and the pending pod is skipped.
	for _, l := range []string{"ployd.dev/team=team_1", "ployd.dev/project=prj_1", "ployd.dev/environment=env_1",
		"app.kubernetes.io/managed-by=ployd"} {
		if !strings.Contains(selector, l) {
			t.Errorf("selector %q lacks %s", selector, l)
		}
	}
	var got []string
	for _, l := range lines {
		got = append(got, l.Pod+":"+l.Text)
	}
	if more || strings.Join(got, ",") != "web-a:boom,web-b:world,web-a:hello" {
		t.Fatalf("lines %v more=%v", got, more)
	}
	lines, _, _ = src.Query(context.Background(), scope, runtimelogs.Params{
		Start: start, End: start.Add(time.Minute), Limit: 1, Contains: "wor"})
	if len(lines) != 1 || lines[0].Text != "world" {
		t.Fatalf("filtered %+v", lines)
	}
}

func TestKubeTailFollowsPods(t *testing.T) {
	var selector string
	src := &runtimelogs.Kube{Client: fakeKube(t, &selector), Poll: 10 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seen := map[string]bool{}
	err := src.Tail(ctx, scope, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "", func(l runtimelogs.Line) error {
		seen[l.Pod+":"+l.Text] = true
		if len(seen) == 3 {
			cancel()
		}
		return nil
	})
	if err != nil || !seen["web-a:hello"] || !seen["web-a:boom"] || !seen["web-b:world"] {
		t.Fatalf("seen %v err %v", seen, err)
	}
}

func TestNoSourceOutsideACluster(t *testing.T) {
	if runtimelogs.New("off", "", nil, nil) != nil {
		t.Fatal("expected no source")
	}
}

// An external Loki behind a bearer token gets it on queries and on the tail.
func TestLokiAuth(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string
	)
	add := func(v string) { mu.Lock(); seen = append(seen, v); mu.Unlock() }
	mux := http.NewServeMux()
	mux.HandleFunc("/loki/api/v1/query_range", func(w http.ResponseWriter, r *http.Request) {
		add(r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"data":{"result":[]}}`))
	})
	mux.Handle("/loki/api/v1/tail", websocket.Handler(func(c *websocket.Conn) {
		add(c.Request().Header.Get("Authorization"))
	}))
	loki := httptest.NewServer(mux)
	defer loki.Close()
	auth := &obsauth.Auth{Token: "tok"}
	src := runtimelogs.New("external", loki.URL, nil, auth.Client(5*time.Second))
	src.(*runtimelogs.Loki).Auth = auth
	if _, _, err := src.Query(context.Background(), scope, runtimelogs.Params{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	_ = src.Tail(context.Background(), scope, time.Unix(0, 5), "", func(runtimelogs.Line) error { return nil })
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "Bearer tok" || seen[1] != "Bearer tok" {
		t.Fatalf("Authorization headers: %q", seen)
	}
}
