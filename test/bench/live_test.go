// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

//go:build bench

package bench

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBench runs every case of every fixture PLOYD_BENCH_RUNS times
// against an installed Ployd (the chart with values-kind.yaml and the fake
// GitHub, as the e2e suite installs it), writes results.json and
// results.md to PLOYD_BENCH_OUT, and fails when the Vite source-change p50
// is over PLOYD_BENCH_GATE (default 20s).
//
// Settings (all optional):
//
//	PLOYD_BENCH_API          ployd-api base URL (default: port-forward svc/ployd-api)
//	PLOYD_BENCH_FAKE_GITHUB  fake GitHub base URL (default: port-forward svc/ployd-fake-github)
//	PLOYD_BENCH_EDGE         host:port of the Gateway's HTTPS listener (default: port-forward Envoy)
//	PLOYD_BENCH_CA_FILE      PEM to trust (default: the kind dev CA from cert-manager)
//	PLOYD_BENCH_TOKEN        API token (default the e2e bootstrap token)
//	PLOYD_BENCH_MAIN_DOMAIN  default ployd.test
//	PLOYD_BENCH_NAMESPACE    default ployd-system
//	PLOYD_BENCH_FIXTURES     comma list (default all five)
//	PLOYD_BENCH_CASES        comma list (default all four)
//	PLOYD_BENCH_RUNS         runs per case (default 5)
//	PLOYD_BENCH_TIMEOUT      per sample (default 15m)
//	PLOYD_BENCH_OUT          output directory (default test/bench/out)
//	PLOYD_BENCH_COMMIT       Ployd commit to name in the report
func TestBench(t *testing.T) {
	cfg := loadConfig(t)
	r := &runner{cfg: cfg, t: t}
	r.connect()

	report := Report{StartedAt: time.Now(), Commit: cfg.commit, RunsEach: cfg.runs, GateLimit: Seconds(cfg.gate)}
	for _, f := range Fixtures() {
		if !slices.Contains(cfg.fixtures, f.Name) {
			continue
		}
		report.Samples = append(report.Samples, r.fixture(f)...)
		// Write as we go: a later fixture timing out still leaves results.
		report.Stats = Summarize(report.Samples)
		r.write(report)
	}
	report.FinishedAt = time.Now()
	report.Stats = Summarize(report.Samples)
	gateErr := error(nil)
	if slices.Contains(cfg.fixtures, GateFixture) && slices.Contains(cfg.cases, GateCase) {
		gateErr = Gate(report.Stats, cfg.gate)
	}
	if gateErr != nil {
		report.GateError = gateErr.Error()
	}
	r.write(report)
	t.Log("\n" + report.Markdown())
	if gateErr != nil {
		t.Fatal(gateErr)
	}
}

type config struct {
	api, gh, edge, caFile, token, domain, ns, out, commit string
	fixtures                                              []string
	cases                                                 []Case
	runs                                                  int
	timeout, gate                                         time.Duration
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig(t *testing.T) config {
	c := config{
		api: os.Getenv("PLOYD_BENCH_API"), gh: os.Getenv("PLOYD_BENCH_FAKE_GITHUB"),
		edge: os.Getenv("PLOYD_BENCH_EDGE"), caFile: os.Getenv("PLOYD_BENCH_CA_FILE"),
		token:  env("PLOYD_BENCH_TOKEN", "ployd-dev-bootstrap-token-e2e"),
		domain: env("PLOYD_BENCH_MAIN_DOMAIN", "ployd.test"),
		ns:     env("PLOYD_BENCH_NAMESPACE", "ployd-system"),
		out:    env("PLOYD_BENCH_OUT", "out"),
		commit: os.Getenv("PLOYD_BENCH_COMMIT"),
	}
	for _, f := range Fixtures() {
		c.fixtures = append(c.fixtures, f.Name)
	}
	if v := os.Getenv("PLOYD_BENCH_FIXTURES"); v != "" {
		c.fixtures = strings.Split(v, ",")
	}
	c.cases = Cases
	if v := os.Getenv("PLOYD_BENCH_CASES"); v != "" {
		c.cases = nil
		for _, s := range strings.Split(v, ",") {
			c.cases = append(c.cases, Case(s))
		}
	}
	var err error
	if c.runs, err = strconv.Atoi(env("PLOYD_BENCH_RUNS", "5")); err != nil || c.runs < 1 {
		t.Fatalf("PLOYD_BENCH_RUNS: %v", err)
	}
	if c.timeout, err = time.ParseDuration(env("PLOYD_BENCH_TIMEOUT", "15m")); err != nil {
		t.Fatal(err)
	}
	if c.gate, err = time.ParseDuration(env("PLOYD_BENCH_GATE", "20s")); err != nil {
		t.Fatal(err)
	}
	return c
}

type runner struct {
	cfg  config
	t    *testing.T
	api  *http.Client
	edge *http.Client
	team string
}

// connect fills in the endpoints (port-forwarding what was not given) and
// finds the team.
func (r *runner) connect() {
	if r.cfg.api == "" {
		r.cfg.api = "http://" + portForward(r.t, r.cfg.ns, "svc/ployd-api", 80)
	}
	if r.cfg.gh == "" {
		r.cfg.gh = "http://" + portForward(r.t, r.cfg.ns, "svc/ployd-fake-github", 80)
	}
	if r.cfg.edge == "" {
		out := kubectl(r.t, "get", "svc", "-A", "-l", "gateway.envoyproxy.io/owning-gateway-name=ployd",
			"-o", `jsonpath={.items[0].metadata.namespace}/{.items[0].metadata.name}`)
		ns, name, _ := strings.Cut(strings.TrimSpace(out), "/")
		r.cfg.edge = portForward(r.t, ns, "svc/"+name, 443)
	}
	pool := x509.NewCertPool()
	if r.cfg.caFile != "" {
		b, err := os.ReadFile(r.cfg.caFile)
		if err != nil {
			r.t.Fatal(err)
		}
		pool.AppendCertsFromPEM(b)
	} else {
		for _, key := range []string{`ca\.crt`, `tls\.crt`} {
			out, err := run(30*time.Second, "kubectl", "-n", "cert-manager", "get", "secret", "ployd-dev-ca", "-o", "jsonpath={.data."+key+"}")
			if pem, derr := base64.StdEncoding.DecodeString(out); err == nil && derr == nil {
				pool.AppendCertsFromPEM(pem)
			}
		}
	}
	edge := r.cfg.edge
	r.edge = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, edge)
		},
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	r.api = &http.Client{Timeout: 60 * time.Second}

	var teams struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := r.call(http.MethodGet, "/api/v1/teams", nil, http.StatusOK, &teams); err != nil || len(teams.Items) == 0 {
		r.t.Fatalf("teams: %v %+v", err, teams)
	}
	r.team = teams.Items[0].ID
}

// fixture benchmarks one fixture: it loads the fixture's whole tree (with
// generated files) into acme/<name>, deploys it once untimed, then times
// each case cfg.runs times.
func (r *runner) fixture(f Fixture) []Sample {
	t := r.t
	tree, err := Tree(f)
	if err != nil {
		t.Fatal(err)
	}
	proj, err := r.project(f.Name)
	if err != nil {
		return []Sample{{Fixture: f.Name, Case: Source, Err: "project: " + err.Error()}}
	}
	// Setup: the whole tree, so the generated files are in the repository.
	setup := fmt.Sprintf("setup-%d", time.Now().UnixNano())
	tree[f.MarkerFile] = []byte(f.Marker(setup))
	if s := r.timed(f, proj, Source, 0, tree, setup, false); s.Err != "" {
		return []Sample{{Fixture: f.Name, Case: Source, Err: "setup deploy: " + s.Err}}
	}
	current := setup
	var samples []Sample
	for run := 1; run <= r.cfg.runs; run++ {
		for _, c := range r.cfg.cases {
			token := fmt.Sprintf("%s-%d-%d", c, run, time.Now().UnixNano())
			changes, err := Changes(f, c, tree, token, run)
			if err != nil {
				t.Fatal(err)
			}
			if c == Identical {
				token = current
			}
			s := r.timed(f, proj, c, run, changes, token, c == Cold)
			t.Logf("%s %s run %d: %v %s", f.Name, c, run, s.Total(), s.Err)
			// Main now holds this token whether or not it served; an
			// identical push keeps the previous one.
			if c != Identical {
				current = token
			}
			samples = append(samples, s)
		}
	}
	return samples
}

type project struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

func (r *runner) project(slug string) (project, error) {
	var st struct {
		Repos []struct {
			FullName       string `json:"fullName"`
			InstallationID int64  `json:"installationId"`
		} `json:"repos"`
	}
	if err := r.ghCall(http.MethodGet, "/__fake/state", nil, &st); err != nil {
		return project{}, err
	}
	var inst int64
	for _, rp := range st.Repos {
		if rp.FullName == "acme/"+slug {
			inst = rp.InstallationID
		}
	}
	if inst == 0 {
		return project{}, fmt.Errorf("the fake GitHub has no acme/%s", slug)
	}
	var p project
	err := r.call(http.MethodPost, "/api/v1/teams/"+r.team+"/projects", map[string]any{
		"name": slug, "slug": slug, "repo": map[string]any{"owner": "acme", "name": slug, "installationId": inst},
	}, http.StatusCreated, &p)
	if err == nil {
		return p, nil
	}
	var list struct {
		Items []project `json:"items"`
	}
	if lerr := r.call(http.MethodGet, "/api/v1/teams/"+r.team+"/projects?limit=100", nil, http.StatusOK, &list); lerr != nil {
		return project{}, errors.Join(err, lerr)
	}
	for _, it := range list.Items {
		if it.Slug == slug {
			return it, nil
		}
	}
	return project{}, err
}

// timed makes one push (or, cold, a commit and a cache-less build) and
// waits for token to serve.
func (r *runner) timed(f Fixture, p project, c Case, run int, changes map[string][]byte, token string, cold bool) Sample {
	s := Sample{Fixture: f.Name, Case: c, Run: run}
	files := map[string]string{}
	for k, v := range changes {
		files[k] = string(v)
	}
	body := map[string]any{"repo": "acme/" + f.Name, "branch": "main", "message": fmt.Sprintf("bench %s %d", c, run), "files": files}
	deadline := time.Now().Add(r.cfg.timeout)
	if cold {
		var res struct {
			SHA string `json:"sha"`
		}
		if err := r.ghCall(http.MethodPost, "/__fake/commit", body, &res); err != nil {
			s.Err = "commit: " + err.Error()
			return s
		}
		s.Commit = res.SHA
		var b struct {
			ID string `json:"id"`
		}
		if err := r.call(http.MethodPost, "/api/v1/projects/"+p.ID+"/builds",
			map[string]any{"branch": "main", "commitSha": res.SHA, "skipCache": true}, http.StatusCreated, &b); err != nil {
			s.Err = "build request: " + err.Error()
			return s
		}
		s.PushAt, s.BuildID = time.Now(), b.ID
	} else {
		var res struct {
			SHA        string `json:"sha"`
			StatusCode int    `json:"statusCode"`
			Response   string `json:"response"`
		}
		if err := r.ghCall(http.MethodPost, "/__fake/push", body, &res); err != nil {
			s.Err = "push: " + err.Error()
			return s
		}
		s.PushAt, s.Commit = time.Now(), res.SHA
		if res.StatusCode/100 != 2 {
			s.Err = fmt.Sprintf("webhook answered %d: %s", res.StatusCode, res.Response)
			return s
		}
	}

	// The build: by id (cold) or the newest build of the commit.
	for {
		if time.Now().After(deadline) {
			s.Err = fmt.Sprintf("timed out waiting for the build of %.12s (%s)", s.Commit, s.Status)
			return s
		}
		var list struct {
			Items []struct {
				ID, CommitSHA, Status, FailureReason string
			} `json:"items"`
		}
		if err := r.call(http.MethodGet, "/api/v1/projects/"+p.ID+"/builds?branch=main&limit=50", nil, http.StatusOK, &list); err == nil {
			for _, b := range list.Items {
				if (s.BuildID != "" && b.ID == s.BuildID) || (s.BuildID == "" && b.CommitSHA == s.Commit) {
					s.BuildID, s.Status = b.ID, b.Status
					if b.Status == "failed" || b.Status == "cancelled" {
						s.Err = "build " + b.Status + ": " + b.FailureReason
						return s
					}
					break
				}
			}
		}
		if s.Status == "succeeded" || s.Status == "skipped" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Traffic switched: the first 200 with the token.
	host := p.Slug + "." + r.cfg.domain
	fetch := func(path string) (int, string, error) {
		resp, err := r.edge.Get("https://" + host + path)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		return resp.StatusCode, string(b), err
	}
	var last error
	for {
		ok, err := Serves(fetch, f.ProbePath, token)
		if ok {
			s.ServedAt = time.Now()
			break
		}
		last = err
		if time.Now().After(deadline) {
			s.Err = fmt.Sprintf("timed out waiting for %s%s to serve %q: %v", host, f.ProbePath, token, last)
			return s
		}
		time.Sleep(250 * time.Millisecond)
	}
	r.events(p, &s)
	return s
}

// events reads the build's events (newest first; a few pages at most).
func (r *runner) events(p project, s *Sample) {
	cursor := ""
	for range 5 {
		var page struct {
			Items      []Event `json:"items"`
			NextCursor string  `json:"nextCursor"`
		}
		path := "/api/v1/events?project=" + p.ID + "&limit=100"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		if err := r.call(http.MethodGet, path, nil, http.StatusOK, &page); err != nil {
			r.t.Logf("events: %v", err)
			return
		}
		ApplyEvents(s, page.Items)
		if !s.BuildStarted.IsZero() || page.NextCursor == "" {
			return
		}
		cursor = page.NextCursor
	}
}

func (r *runner) call(method, path string, in any, want int, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, r.cfg.api+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.api.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s: %d %.300s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (r *runner) ghCall(method, path string, in any, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, r.cfg.gh+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.api.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fake %s: %d %.300s", path, resp.StatusCode, b)
	}
	return json.Unmarshal(b, out)
}

func (r *runner) write(rep Report) {
	if err := os.MkdirAll(r.cfg.out, 0o755); err != nil {
		r.t.Fatal(err)
	}
	b, _ := json.MarshalIndent(rep, "", "  ")
	md := rep.Markdown()
	for name, content := range map[string][]byte{"results.json": b, "results.md": []byte(md)} {
		if err := os.WriteFile(filepath.Join(r.cfg.out, name), content, 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
}

func run(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := run(time.Minute, "kubectl", args...)
	if err != nil {
		t.Fatalf("kubectl %v: %v\n%s", args, err, out)
	}
	return out
}

var forwardRE = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)

// portForward runs kubectl port-forward for the whole test and returns
// 127.0.0.1:<local port>.
func portForward(t *testing.T, ns, target string, port int) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "kubectl", "-n", ns, "port-forward", target, fmt.Sprintf(":%d", port), "--address", "127.0.0.1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if m := forwardRE.FindStringSubmatch(sc.Text()); m != nil {
				select {
				case found <- "127.0.0.1:" + m[1]:
				default:
				}
			}
		}
	}()
	select {
	case addr := <-found:
		return addr
	case <-time.After(30 * time.Second):
		t.Fatalf("port-forward %s/%s did not start", ns, target)
		return ""
	}
}
